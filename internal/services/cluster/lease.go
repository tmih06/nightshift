package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"time"
)

const (
	leaseAPIVersion = "coordination.k8s.io/v1"
	leaseKind       = "Lease"
	leaseAPIPath    = "/apis/coordination.k8s.io/v1/namespaces/" + Namespace + "/leases"
	microTimeLayout = "2006-01-02T15:04:05.000000Z"
)

// LeaseRecord summarizes a coordination.k8s.io/v1 Lease.
type LeaseRecord struct {
	Holder               string
	LeaseDurationSeconds int32
	AcquireTime          time.Time
	RenewTime            time.Time
	ResourceVersion      string
}

type k8sLease struct {
	APIVersion string       `json:"apiVersion"`
	Kind       string       `json:"kind"`
	Metadata   k8sLeaseMeta `json:"metadata"`
	Spec       k8sLeaseSpec `json:"spec"`
}

type k8sLeaseMeta struct {
	Name            string `json:"name"`
	Namespace       string `json:"namespace,omitempty"`
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

type k8sLeaseSpec struct {
	HolderIdentity       *string `json:"holderIdentity,omitempty"`
	LeaseDurationSeconds *int32  `json:"leaseDurationSeconds,omitempty"`
	AcquireTime          *string `json:"acquireTime,omitempty"`
	RenewTime            *string `json:"renewTime,omitempty"`
	LeaseTransitions     *int32  `json:"leaseTransitions,omitempty"`
}

// AcquireOrRenewLease acquires or renews the named coordination.k8s.io/v1 Lease
// for holder. It returns held=true only when this call owns the Lease.
func (c *KubeClient) AcquireOrRenewLease(ctx context.Context, name, holder string, duration time.Duration) (bool, error) {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()

	secs := leaseSeconds(duration)
	now := time.Now().UTC()
	cur, found, err := c.getLease(ctx, name)
	if err != nil {
		return false, err
	}
	if !found {
		return c.createLease(ctx, newLease(name, holder, secs, now))
	}
	return c.claimOrRenewLease(ctx, cur, holder, secs, now)
}

// ReleaseLease relinquishes the named Lease if currently held by holder.
func (c *KubeClient) ReleaseLease(ctx context.Context, name, holder string) error {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()

	cur, found, err := c.getLease(ctx, name)
	if err != nil || !found {
		return err
	}
	if leaseHolder(cur) != holder {
		return nil
	}
	empty := ""
	nowStr := formatMicroTime(time.Now().UTC())
	cur.APIVersion = leaseAPIVersion
	cur.Kind = leaseKind
	cur.Metadata.Namespace = Namespace
	cur.Spec.HolderIdentity = &empty
	cur.Spec.RenewTime = &nowStr
	_, err = c.replaceLease(ctx, cur)
	if IsConflict(err) || IsNotFound(err) {
		return nil
	}
	return err
}

func (c *KubeClient) claimOrRenewLease(ctx context.Context, cur k8sLease, holder string, secs int32, now time.Time) (bool, error) {
	curHolder := leaseHolder(cur)
	if curHolder != holder && curHolder != "" && !leaseExpired(cur, now) {
		return false, nil
	}
	nowStr := formatMicroTime(now)
	cur.APIVersion = leaseAPIVersion
	cur.Kind = leaseKind
	cur.Metadata.Namespace = Namespace
	cur.Spec.HolderIdentity = &holder
	cur.Spec.LeaseDurationSeconds = &secs
	cur.Spec.RenewTime = &nowStr
	if curHolder != holder {
		cur.Spec.AcquireTime = &nowStr
		transitions := int32(1)
		if cur.Spec.LeaseTransitions != nil {
			transitions = *cur.Spec.LeaseTransitions + 1
		}
		cur.Spec.LeaseTransitions = &transitions
	}
	return c.replaceLease(ctx, cur)
}

func (c *KubeClient) getLease(ctx context.Context, name string) (k8sLease, bool, error) {
	if c.api != nil {
		status, raw, err := c.api.request(ctx, http.MethodGet, leaseItemPath(name), "", nil)
		if err != nil {
			return k8sLease{}, false, err
		}
		if status == http.StatusNotFound {
			return k8sLease{}, false, nil
		}
		if status >= 300 {
			return k8sLease{}, false, newStatusError("get lease "+name, status, raw)
		}
		return decodeLease(name, raw)
	}
	raw, err := kubectlIn(ctx, Namespace, nil, []string{kubectlGet, "lease.coordination.k8s.io", name, "-o", kubectlJSON})
	if err != nil {
		if IsNotFound(err) {
			return k8sLease{}, false, nil
		}
		return k8sLease{}, false, err
	}
	return decodeLease(name, raw)
}

func (c *KubeClient) createLease(ctx context.Context, l k8sLease) (bool, error) {
	if c.api != nil {
		status, raw, err := c.api.request(ctx, http.MethodPost, leaseAPIPath, contentTypeJSON, l)
		if err != nil {
			return false, err
		}
		if status == http.StatusConflict {
			return false, nil
		}
		if status >= 300 {
			return false, newStatusError("create lease "+l.Metadata.Name, status, raw)
		}
		return true, nil
	}
	payload, err := json.Marshal(l)
	if err != nil {
		return false, fmt.Errorf("encode lease %s: %w", l.Metadata.Name, err)
	}
	_, err = kubectlIn(ctx, Namespace, payload, []string{"create", "-f", "-"})
	if err != nil {
		if IsConflict(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (c *KubeClient) replaceLease(ctx context.Context, l k8sLease) (bool, error) {
	if c.api != nil {
		status, raw, err := c.api.request(ctx, http.MethodPut, leaseItemPath(l.Metadata.Name), contentTypeJSON, l)
		if err != nil {
			return false, err
		}
		if status == http.StatusConflict {
			return false, nil
		}
		if status >= 300 {
			return false, newStatusError("update lease "+l.Metadata.Name, status, raw)
		}
		return true, nil
	}
	payload, err := json.Marshal(l)
	if err != nil {
		return false, fmt.Errorf("encode lease %s: %w", l.Metadata.Name, err)
	}
	_, err = kubectlIn(ctx, Namespace, payload, []string{"replace", "-f", "-"})
	if err != nil {
		if IsConflict(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func newLease(name, holder string, secs int32, now time.Time) k8sLease {
	nowStr := formatMicroTime(now)
	var zero int32
	return k8sLease{
		APIVersion: leaseAPIVersion,
		Kind:       leaseKind,
		Metadata:   k8sLeaseMeta{Name: name, Namespace: Namespace},
		Spec: k8sLeaseSpec{
			HolderIdentity:       &holder,
			LeaseDurationSeconds: &secs,
			AcquireTime:          &nowStr,
			RenewTime:            &nowStr,
			LeaseTransitions:     &zero,
		},
	}
}

func leaseItemPath(name string) string {
	return leaseAPIPath + "/" + url.PathEscape(name)
}

func decodeLease(name string, raw []byte) (k8sLease, bool, error) {
	var l k8sLease
	if err := json.Unmarshal(raw, &l); err != nil {
		return k8sLease{}, false, fmt.Errorf("parse lease %s: %w", name, err)
	}
	return l, true, nil
}

func leaseHolder(l k8sLease) string {
	if l.Spec.HolderIdentity == nil {
		return ""
	}
	return *l.Spec.HolderIdentity
}

func leaseExpired(l k8sLease, now time.Time) bool {
	if l.Spec.RenewTime == nil || *l.Spec.RenewTime == "" {
		return true
	}
	renew, err := time.Parse(time.RFC3339Nano, *l.Spec.RenewTime)
	if err != nil {
		return true
	}
	dur := int32(15)
	if l.Spec.LeaseDurationSeconds != nil && *l.Spec.LeaseDurationSeconds > 0 {
		dur = *l.Spec.LeaseDurationSeconds
	}
	return !now.Before(renew.Add(time.Duration(dur) * time.Second))
}

func leaseSeconds(d time.Duration) int32 {
	secs := d / time.Second
	if secs < 1 {
		return 1
	}
	if secs > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(secs)
}

func formatMicroTime(t time.Time) string {
	return t.UTC().Format(microTimeLayout)
}
