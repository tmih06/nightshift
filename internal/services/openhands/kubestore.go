package openhands

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/tmih06/nightshift/internal/services/cluster"
)

const (
	// Pool is the warm pool of OpenHands Agent Server sandboxes.
	Pool = "openhands-pool"

	controlClaimName        = "openhands-control"
	labelOpenHands          = "nightshift.dev/openhands"
	labelOpenHandsRole      = "nightshift.dev/openhands-role"
	annotationConversations = "nightshift.dev/conversations"
	inventoryTTL            = 2 * time.Second
)

// KubeStore stores conversation ownership on the Kubernetes claims that own
// the sandboxes, so every nightshiftd replica and restart sees the same map.
type KubeStore struct {
	Namespace string

	mu     sync.Mutex
	inv    *inventory
	invAt  time.Time
	reads  singleflight.Group
	client *http.Client
}

// NewKubeStore returns the production store. It acts in Nightshift's namespace
// through the same kubectl context as the rest of the services.
func NewKubeStore() *KubeStore {
	return &KubeStore{
		Namespace: cluster.Namespace,
		client:    &http.Client{Timeout: 700 * time.Millisecond},
	}
}

type claimRecord struct {
	Name          string
	Role          string
	Sandbox       string
	Conversations []string
}

type podRecord struct {
	Name  string
	IP    string
	Phase string
}

type inventory struct {
	claims         map[string]claimRecord
	byConversation map[string]string
	pods           map[string]podRecord
}

type claimListJSON struct {
	Items []claimJSON `json:"items"`
}

type claimJSON struct {
	Metadata struct {
		Name        string            `json:"name"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Status struct {
		Sandbox struct {
			Name string `json:"name"`
		} `json:"sandbox"`
	} `json:"status"`
}

type podListJSON struct {
	Items []struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Status struct {
			Phase string `json:"phase"`
			IP    string `json:"podIP"`
		} `json:"status"`
	} `json:"items"`
}

func (s *KubeStore) namespace() string {
	if s.Namespace != "" {
		return s.Namespace
	}
	return cluster.Namespace
}

func (s *KubeStore) kubectl(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := cluster.KubectlInput(ctx, s.namespace(), input, args...)
	if err != nil {
		return nil, fmt.Errorf("read or change OpenHands sandboxes: %w", err)
	}
	return out, nil
}

func (s *KubeStore) invalidate() {
	s.mu.Lock()
	s.inv = nil
	s.mu.Unlock()
}

func (s *KubeStore) inventory(ctx context.Context) (*inventory, error) {
	s.mu.Lock()
	if s.inv != nil && time.Since(s.invAt) < inventoryTTL {
		inv := s.inv
		s.mu.Unlock()
		return inv, nil
	}
	s.mu.Unlock()
	v, err, _ := s.reads.Do("inventory", func() (any, error) {
		return s.readInventory(ctx)
	})
	if err != nil {
		return nil, fmt.Errorf("read the shared OpenHands sandbox inventory: %w", err)
	}
	inv, ok := v.(*inventory)
	if !ok {
		return nil, errors.New("the OpenHands inventory cache answered with the wrong type")
	}
	s.mu.Lock()
	s.inv, s.invAt = inv, time.Now()
	s.mu.Unlock()
	return inv, nil
}

func (s *KubeStore) readInventory(ctx context.Context) (*inventory, error) {
	inv := &inventory{
		claims:         map[string]claimRecord{},
		byConversation: map[string]string{},
		pods:           map[string]podRecord{},
	}
	claimsRaw, err := s.kubectl(ctx, nil, "get", "sandboxclaims", "-l", labelOpenHands+"=true", "-o", "json")
	if err != nil {
		return nil, err
	}
	var claims claimListJSON
	if err := json.Unmarshal(claimsRaw, &claims); err != nil {
		return nil, fmt.Errorf("read the OpenHands claims: %w", err)
	}
	for _, item := range claims.Items {
		rec := recordOfClaim(item)
		inv.claims[rec.Name] = rec
		for _, id := range rec.Conversations {
			inv.byConversation[id] = rec.Name
		}
	}
	podsRaw, err := s.kubectl(ctx, nil, "get", "pods", "-o", "json")
	if err != nil {
		return nil, err
	}
	var pods podListJSON
	if err := json.Unmarshal(podsRaw, &pods); err != nil {
		return nil, fmt.Errorf("read the OpenHands pods: %w", err)
	}
	for _, item := range pods.Items {
		inv.pods[item.Metadata.Name] = podRecord{Name: item.Metadata.Name, IP: item.Status.IP, Phase: item.Status.Phase}
	}
	return inv, nil
}

func recordOfClaim(item claimJSON) claimRecord {
	annotations := item.Metadata.Annotations
	ids := splitIDs(annotations[annotationConversations])
	role := annotations["nightshift.dev/role"]
	if item.Metadata.Name == controlClaimName {
		role = "control"
	}
	return claimRecord{
		Name: item.Metadata.Name, Role: role, Sandbox: item.Status.Sandbox.Name,
		Conversations: ids,
	}
}

func splitIDs(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func sandboxOf(inv *inventory, rec claimRecord, control bool) Sandbox {
	pod := inv.pods[rec.Sandbox]
	return Sandbox{
		Claim: rec.Name, Pod: rec.Sandbox, IP: pod.IP,
		ConversationIDs: append([]string(nil), rec.Conversations...), Control: control,
	}
}

// Control returns the control sandbox, creating its claim on first use.
func (s *KubeStore) Control(ctx context.Context) (Sandbox, error) {
	if inv, err := s.inventory(ctx); err == nil {
		if rec, ok := inv.claims[controlClaimName]; ok {
			if sb := sandboxOf(inv, rec, true); sb.IP != "" {
				return sb, nil
			}
		}
	}
	if err := s.applyClaim(ctx, controlClaimName, "control", nil); err != nil {
		return Sandbox{}, err
	}
	s.invalidate()
	return s.waitReady(ctx, controlClaimName, true)
}

// EnsureConversation claims a sandbox for a conversation. The claim name is
// derived from the conversation id, so a retry or another replica converges on
// the same claim rather than making a second sandbox.
func (s *KubeStore) EnsureConversation(ctx context.Context, id string) (Sandbox, bool, error) {
	if sb, ok, err := s.Lookup(ctx, id); err != nil {
		return Sandbox{}, false, err
	} else if ok && sb.IP != "" {
		return sb, false, nil
	}
	name := conversationClaimName(id)
	created := true
	ids := []string{id}
	if raw, err := s.kubectl(ctx, nil, "get", "sandboxclaim", name, "-o", "json"); err == nil {
		var item claimJSON
		if json.Unmarshal(raw, &item) == nil && item.Metadata.Name == name {
			created = false
			for _, existing := range recordOfClaim(item).Conversations {
				if existing != id {
					ids = append(ids, existing)
				}
			}
		}
	}
	if err := s.applyClaim(ctx, name, "conversation", ids); err != nil {
		return Sandbox{}, false, err
	}
	s.invalidate()
	sb, err := s.waitReady(ctx, name, false)
	return sb, created, err
}

func (s *KubeStore) applyClaim(ctx context.Context, name, role string, ids []string) error {
	annotations := fmt.Sprintf("nightshift.dev/role: %q", role)
	if len(ids) != 0 {
		annotations += fmt.Sprintf("\n    %s: %q", annotationConversations, strings.Join(ids, ","))
	}
	manifest := fmt.Sprintf(`apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxClaim
metadata:
  name: %s
  namespace: %s
  labels:
    %s: "true"
    %s: %q
  annotations:
    %s
spec:
  warmPoolRef:
    name: %s
  lifecycle:
    shutdownPolicy: Delete
`, name, s.namespace(), labelOpenHands, labelOpenHandsRole, role, annotations, Pool)
	if _, err := s.kubectl(ctx, []byte(manifest), "apply", "-f", "-"); err != nil {
		return fmt.Errorf("claim an OpenHands sandbox: %w", err)
	}
	return nil
}

func conversationClaimName(id string) string {
	compact := strings.ToLower(strings.ReplaceAll(id, "-", ""))
	if len(compact) == 32 && compact == strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') {
			return r
		}
		return -1
	}, compact) {
		return "ohc-" + compact
	}
	sum := sha256.Sum256([]byte(id))
	return "ohc-" + hex.EncodeToString(sum[:16])
}

func (s *KubeStore) waitReady(ctx context.Context, claim string, control bool) (Sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for {
		sb, ready := s.readySandbox(ctx, claim, control)
		if ready {
			return sb, nil
		}
		select {
		case <-ctx.Done():
			return Sandbox{}, fmt.Errorf("wait for OpenHands sandbox %s: %w", claim, ctx.Err())
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (s *KubeStore) readySandbox(ctx context.Context, claim string, control bool) (Sandbox, bool) {
	raw, err := s.kubectl(ctx, nil, "get", "sandboxclaim", claim, "-o", "json")
	if err != nil {
		return Sandbox{}, false
	}
	var item claimJSON
	if err := json.Unmarshal(raw, &item); err != nil || item.Status.Sandbox.Name == "" {
		return Sandbox{}, false
	}
	pod, err := s.pod(ctx, item.Status.Sandbox.Name)
	if err != nil || pod.IP == "" || pod.Phase != "Running" || s.probe(ctx, pod.IP) != nil {
		return Sandbox{}, false
	}
	inv, err := s.inventory(ctx)
	if err == nil {
		if rec, ok := inv.claims[claim]; ok {
			return sandboxOf(inv, rec, control), true
		}
	}
	return Sandbox{Claim: claim, Pod: pod.Name, IP: pod.IP, Control: control}, true
}

func (s *KubeStore) pod(ctx context.Context, name string) (podRecord, error) {
	raw, err := s.kubectl(ctx, nil, "get", "pod", name, "-o", "json")
	if err != nil {
		return podRecord{}, err
	}
	var item struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Status struct {
			Phase string `json:"phase"`
			IP    string `json:"podIP"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return podRecord{}, fmt.Errorf("read pod %s: %w", name, err)
	}
	return podRecord{Name: item.Metadata.Name, IP: item.Status.IP, Phase: item.Status.Phase}, nil
}

func (s *KubeStore) probe(ctx context.Context, ip string) error {
	ctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ip+":8000/alive", http.NoBody)
	if err != nil {
		return fmt.Errorf("build the OpenHands readiness probe: %w", err)
	}
	client := s.client
	if client == nil {
		client = &http.Client{Timeout: 700 * time.Millisecond}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("probe the OpenHands sandbox: %w", err)
	}
	_, copyErr := io.Copy(io.Discard, resp.Body)
	closeErr := resp.Body.Close()
	if copyErr != nil {
		return fmt.Errorf("read the OpenHands readiness probe: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close the OpenHands readiness probe: %w", closeErr)
	}
	return nil
}

// Lookup finds the sandbox whose claim remembers id.
func (s *KubeStore) Lookup(ctx context.Context, id string) (Sandbox, bool, error) {
	inv, err := s.inventory(ctx)
	if err != nil {
		return Sandbox{}, false, err
	}
	claim, ok := inv.byConversation[id]
	if !ok {
		return Sandbox{}, false, nil
	}
	return sandboxOf(inv, inv.claims[claim], false), true, nil
}

// List is every conversation sandbox known by its claims.
func (s *KubeStore) List(ctx context.Context) ([]Sandbox, error) {
	inv, err := s.inventory(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(inv.claims))
	for name, rec := range inv.claims {
		if rec.Role != "control" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	out := make([]Sandbox, 0, len(names))
	for _, name := range names {
		sb := sandboxOf(inv, inv.claims[name], false)
		if sb.IP != "" {
			out = append(out, sb)
		}
	}
	return out, nil
}

// CopyState copies the Agent Server user-level state tree. Settings, secrets,
// provider connections and profiles live under /home/openhands/.openhands when
// OH_PERSISTENCE_DIR is unset; conversation state lives elsewhere and is not
// copied.
func (s *KubeStore) CopyState(ctx context.Context, from, to Sandbox) error {
	if from.Pod == "" || to.Pod == "" {
		return errors.New("copy OpenHands state: both sandboxes need a pod")
	}
	if from.Pod == to.Pod {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	produce := cluster.Command(ctx, s.namespace(), "exec", from.Pod, "--", "sh", "-c",
		"cd /home/openhands && mkdir -p .openhands && tar cf - .openhands")
	consume := cluster.Command(ctx, s.namespace(), "exec", "-i", to.Pod, "--", "sh", "-c",
		"cd /home/openhands && mkdir -p .openhands && tar xf -")
	var produceErr, consumeErr bytes.Buffer
	produce.Stderr = &produceErr
	consume.Stderr = &consumeErr
	pipe, err := produce.StdoutPipe()
	if err != nil {
		return fmt.Errorf("copy OpenHands state: %w", err)
	}
	consume.Stdin = pipe
	if err := consume.Start(); err != nil {
		return fmt.Errorf("copy OpenHands state into %s: %w", to.Pod, err)
	}
	if err := produce.Start(); err != nil {
		return errors.Join(fmt.Errorf("read OpenHands state from %s: %w", from.Pod, err), consume.Wait())
	}
	produceWait := produce.Wait()
	consumeWait := consume.Wait()
	if produceWait != nil {
		return fmt.Errorf("read OpenHands state from %s: %w: %s", from.Pod, produceWait, strings.TrimSpace(produceErr.String()))
	}
	if consumeWait != nil {
		return fmt.Errorf("write OpenHands state to %s: %w: %s", to.Pod, consumeWait, strings.TrimSpace(consumeErr.String()))
	}
	return nil
}

// Associate adds id to a claim's ownership list.
func (s *KubeStore) Associate(ctx context.Context, claim, id string) error {
	rec, err := s.claim(ctx, claim)
	if err != nil {
		return err
	}
	for _, existing := range rec.Conversations {
		if existing == id {
			return nil
		}
	}
	ids := append(append([]string(nil), rec.Conversations...), id)
	sort.Strings(ids)
	if err := s.patchConversations(ctx, claim, ids); err != nil {
		return err
	}
	s.invalidate()
	return nil
}

// RemoveConversation removes id from a claim's ownership list.
func (s *KubeStore) RemoveConversation(ctx context.Context, claim, id string) (int, error) {
	rec, err := s.claim(ctx, claim)
	if err != nil {
		return 0, err
	}
	ids := make([]string, 0, len(rec.Conversations))
	for _, existing := range rec.Conversations {
		if existing != id {
			ids = append(ids, existing)
		}
	}
	if err := s.patchConversations(ctx, claim, ids); err != nil {
		return 0, err
	}
	s.invalidate()
	return len(ids), nil
}

func (s *KubeStore) claim(ctx context.Context, name string) (claimRecord, error) {
	raw, err := s.kubectl(ctx, nil, "get", "sandboxclaim", name, "-o", "json")
	if err != nil {
		return claimRecord{}, err
	}
	var item claimJSON
	if err := json.Unmarshal(raw, &item); err != nil {
		return claimRecord{}, fmt.Errorf("read OpenHands claim %s: %w", name, err)
	}
	return recordOfClaim(item), nil
}

func (s *KubeStore) patchConversations(ctx context.Context, claim string, ids []string) error {
	patch := map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]string{annotationConversations: strings.Join(ids, ",")},
		},
	}
	raw, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("encode the OpenHands conversation patch: %w", err)
	}
	if _, err := s.kubectl(ctx, raw, "patch", "sandboxclaim", claim, "--type", "merge", "-p", string(raw)); err != nil {
		return fmt.Errorf("record the OpenHands conversations on %s: %w", claim, err)
	}
	return nil
}

// Delete deletes the claim; its shutdown policy deletes the sandbox.
func (s *KubeStore) Delete(ctx context.Context, claim string) error {
	if _, err := s.kubectl(ctx, nil, "delete", "sandboxclaim", claim, "--ignore-not-found=true"); err != nil {
		return fmt.Errorf("delete OpenHands claim %s: %w", claim, err)
	}
	s.invalidate()
	return nil
}
