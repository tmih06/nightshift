package openhands

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

type batchGroup struct {
	sandbox   Sandbox
	ids       []string
	positions []int
}

// batchConversations implements GET /api/conversations?ids=... across the
// sandboxes. Each backend answers only for the conversations it owns; the
// facade keeps the client's input order and null for an unknown id.
func (h *Handler) batchConversations(w http.ResponseWriter, r *http.Request) {
	ids := r.URL.Query()["ids"]
	out := make([]json.RawMessage, len(ids))
	for i := range out {
		out[i] = json.RawMessage("null")
	}
	if len(ids) == 0 {
		writeOKJSON(w, out)
		return
	}
	groups, err := h.lookupBatchGroups(r.Context(), ids)
	if err != nil {
		writeDetail(w, http.StatusServiceUnavailable, "the OpenHands sandbox map could not be read: "+err.Error())
		return
	}
	if err := h.fetchBatchGroups(r, groups, out); err != nil {
		writeDetail(w, http.StatusBadGateway, "an OpenHands sandbox did not answer: "+err.Error())
		return
	}
	writeOKJSON(w, out)
}

func (h *Handler) lookupBatchGroups(ctx context.Context, ids []string) (map[string]*batchGroup, error) {
	groups := map[string]*batchGroup{}
	var groupsMu sync.Mutex
	var lookups errgroup.Group
	lookups.SetLimit(8)
	for position, rawID := range ids {
		id := strings.ToLower(rawID)
		lookups.Go(func() error {
			sandbox, found, err := h.store.Lookup(ctx, id)
			if err != nil {
				return fmt.Errorf("look up OpenHands conversation %s: %w", id, err)
			}
			if !found {
				return nil
			}
			groupsMu.Lock()
			group := groups[sandbox.Claim]
			if group == nil {
				group = &batchGroup{sandbox: sandbox}
				groups[sandbox.Claim] = group
			}
			group.ids = append(group.ids, id)
			group.positions = append(group.positions, position)
			groupsMu.Unlock()
			return nil
		})
	}
	if err := lookups.Wait(); err != nil {
		return nil, fmt.Errorf("look up OpenHands conversation sandboxes: %w", err)
	}
	return groups, nil
}

func (h *Handler) fetchBatchGroups(r *http.Request, groups map[string]*batchGroup, out []json.RawMessage) error {
	var requests errgroup.Group
	requests.SetLimit(4)
	for _, group := range groups {
		requests.Go(func() error {
			return h.fetchBatchGroup(r, group, out)
		})
	}
	if err := requests.Wait(); err != nil {
		return fmt.Errorf("fetch OpenHands conversations: %w", err)
	}
	return nil
}

func (h *Handler) fetchBatchGroup(r *http.Request, group *batchGroup, out []json.RawMessage) error {
	query := url.Values{}
	for _, id := range group.ids {
		query.Add("ids", id)
	}
	if include := r.URL.Query().Get("include_skills"); include != "" {
		query.Set("include_skills", include)
	}
	call := backendCall{method: http.MethodGet, path: "/api/conversations", query: query}
	resp, err := h.backendRequest(r, group.sandbox, call)
	if err != nil {
		return err
	}
	if resp.status != http.StatusOK {
		return fmt.Errorf("batch conversations on %s answered %d", group.sandbox.Pod, resp.status)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(resp.body, &items); err != nil {
		return fmt.Errorf("batch conversations on %s: %w", group.sandbox.Pod, err)
	}
	for i, item := range items {
		if i < len(group.positions) && len(item) != 0 {
			out[group.positions[i]] = item
		}
	}
	return nil
}

type conversationPage struct {
	Items       []json.RawMessage `json:"items"`
	NextPageID  *string           `json:"next_page_id"`
	BrokenItems []json.RawMessage `json:"broken_items"`
}

type facadePageToken struct {
	Offset int `json:"o"`
}

func conversationPageWindow(query url.Values) (limit, offset int, err error) {
	limit = 100
	if raw := query.Get("limit"); raw != "" {
		parsed, parseErr := strconv.Atoi(raw)
		if parseErr != nil || parsed < 1 || parsed > 100 {
			return 0, 0, errors.New("limit must be between 1 and 100")
		}
		limit = parsed
	}
	if raw := query.Get("page_id"); raw != "" {
		offset, err = decodeFacadePageToken(raw)
	}
	return limit, offset, err
}

func decodeFacadePageToken(raw string) (int, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return 0, errors.New("page_id is not a facade page token")
	}
	var token facadePageToken
	if err := json.Unmarshal(decoded, &token); err != nil || token.Offset < 0 {
		return 0, errors.New("page_id is not a facade page token")
	}
	return token.Offset, nil
}

// searchConversations merges every sandbox's catalog. Each sandbox is small
// (one root conversation plus its forks and children), so the facade reads
// their pages in full, sorts the merged catalog, and uses an offset token.
func (h *Handler) searchConversations(w http.ResponseWriter, r *http.Request) {
	limit, offset, err := conversationPageWindow(r.URL.Query())
	if err != nil {
		writeDetail(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	all, broken, err := h.mergedConversations(r)
	if err != nil {
		writeDetail(w, http.StatusBadGateway, "an OpenHands sandbox did not answer: "+err.Error())
		return
	}
	sortConversationItems(all, r.URL.Query().Get("sort_order"))
	writeOKJSON(w, facadeConversationPage(all, broken, offset, limit))
}

func (h *Handler) mergedConversations(r *http.Request) (all, broken []json.RawMessage, err error) {
	sandboxes, err := h.store.List(r.Context())
	if err != nil {
		return nil, nil, fmt.Errorf("list OpenHands sandboxes: %w", err)
	}
	type result struct {
		items  []json.RawMessage
		broken []json.RawMessage
	}
	results := make([]result, len(sandboxes))
	var group errgroup.Group
	group.SetLimit(4)
	for i, sandbox := range sandboxes {
		group.Go(func() error {
			items, broken, err := h.collectConversations(r, sandbox)
			if err != nil {
				return err
			}
			results[i] = result{items: items, broken: broken}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, nil, fmt.Errorf("collect OpenHands conversations: %w", err)
	}
	all = make([]json.RawMessage, 0)
	broken = make([]json.RawMessage, 0)
	for _, result := range results {
		all = append(all, result.items...)
		broken = append(broken, result.broken...)
	}
	return all, broken, nil
}

func facadeConversationPage(all, broken []json.RawMessage, offset, limit int) conversationPage {
	if offset > len(all) {
		offset = len(all)
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	page := conversationPage{Items: all[offset:end], BrokenItems: broken}
	if end >= len(all) {
		return page
	}
	raw, err := json.Marshal(facadePageToken{Offset: end})
	if err != nil {
		return page
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	page.NextPageID = &token
	return page
}

func (h *Handler) collectConversations(r *http.Request, sandbox Sandbox) (items, broken []json.RawMessage, err error) {
	base := r.URL.Query().Clone()
	base.Del("page_id")
	base.Set("limit", "100")
	cursor := ""
	for pages := 0; pages < 10; pages++ {
		query := base.Clone()
		if cursor != "" {
			query.Set("page_id", cursor)
		}
		page, err := h.conversationSearchPage(r, sandbox, query)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, page.Items...)
		broken = append(broken, page.BrokenItems...)
		if page.NextPageID == nil || *page.NextPageID == "" || len(page.Items) == 0 {
			return items, broken, nil
		}
		cursor = *page.NextPageID
	}
	return items, broken, nil
}

func (h *Handler) conversationSearchPage(r *http.Request, sandbox Sandbox, query url.Values) (conversationPage, error) {
	call := backendCall{method: http.MethodGet, path: "/api/conversations/search", query: query}
	resp, err := h.backendRequest(r, sandbox, call)
	if err != nil {
		return conversationPage{}, err
	}
	if resp.status != http.StatusOK {
		return conversationPage{}, fmt.Errorf("conversation search on %s answered %d", sandbox.Pod, resp.status)
	}
	var page conversationPage
	if err := json.Unmarshal(resp.body, &page); err != nil {
		return conversationPage{}, fmt.Errorf("conversation search on %s: %w", sandbox.Pod, err)
	}
	return page, nil
}

func sortConversationItems(items []json.RawMessage, order string) {
	field := "created_at"
	if strings.Contains(order, "UPDATED_AT") {
		field = "updated_at"
	}
	desc := order == "" || strings.Contains(order, "DESC")
	sort.SliceStable(items, func(i, j int) bool {
		ti, tj := conversationItemTime(items[i], field), conversationItemTime(items[j], field)
		if desc {
			return ti.After(tj)
		}
		return ti.Before(tj)
	})
}

func conversationItemTime(raw json.RawMessage, field string) time.Time {
	var item map[string]any
	if err := json.Unmarshal(raw, &item); err != nil {
		return time.Time{}
	}
	text, ok := item[field].(string)
	if !ok {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999"} {
		if parsed, err := time.Parse(layout, text); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

// countConversations sums the backends' counts.
func (h *Handler) countConversations(w http.ResponseWriter, r *http.Request) {
	sandboxes, err := h.store.List(r.Context())
	if err != nil {
		writeDetail(w, http.StatusServiceUnavailable, "the OpenHands sandbox map could not be read: "+err.Error())
		return
	}
	counts := make([]int, len(sandboxes))
	var group errgroup.Group
	group.SetLimit(4)
	for i, sandbox := range sandboxes {
		group.Go(func() error {
			count, err := h.conversationCount(r, sandbox)
			if err != nil {
				return err
			}
			counts[i] = count
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		writeDetail(w, http.StatusBadGateway, "an OpenHands sandbox did not answer: "+err.Error())
		return
	}
	total := 0
	for _, count := range counts {
		total += count
	}
	writeOKJSON(w, total)
}

func (h *Handler) conversationCount(r *http.Request, sandbox Sandbox) (int, error) {
	call := backendCall{method: http.MethodGet, path: "/api/conversations/count", query: r.URL.Query()}
	resp, err := h.backendRequest(r, sandbox, call)
	if err != nil {
		return 0, err
	}
	if resp.status != http.StatusOK {
		return 0, fmt.Errorf("conversation count on %s answered %d", sandbox.Pod, resp.status)
	}
	var count int
	if err := json.Unmarshal(resp.body, &count); err != nil {
		return 0, fmt.Errorf("conversation count on %s: %w", sandbox.Pod, err)
	}
	return count, nil
}

type unloadAnswer struct {
	Unloaded            int `json:"unloaded"`
	TrajectoriesPending int `json:"trajectories_pending"`
}

// unloadConversations fans the shutdown drain out to every sandbox and sums
// what each reports.
func (h *Handler) unloadConversations(w http.ResponseWriter, r *http.Request) {
	body, err := readLimited(r.Body, maxSpecialBody)
	if err != nil {
		writeDetail(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	sandboxes, err := h.store.List(r.Context())
	if err != nil {
		writeDetail(w, http.StatusServiceUnavailable, "the OpenHands sandbox map could not be read: "+err.Error())
		return
	}
	answers := make([]unloadAnswer, len(sandboxes))
	var group errgroup.Group
	group.SetLimit(4)
	for i, sandbox := range sandboxes {
		group.Go(func() error {
			answer, err := h.unloadConversation(r, sandbox, body)
			if err != nil {
				return err
			}
			answers[i] = answer
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		writeDetail(w, http.StatusBadGateway, "an OpenHands sandbox did not answer: "+err.Error())
		return
	}
	var total unloadAnswer
	for _, one := range answers {
		total.Unloaded += one.Unloaded
		total.TrajectoriesPending += one.TrajectoriesPending
	}
	writeOKJSON(w, total)
}

func (h *Handler) unloadConversation(r *http.Request, sandbox Sandbox, body []byte) (unloadAnswer, error) {
	call := backendCall{method: http.MethodPost, path: "/api/conversations/unload", query: r.URL.Query(), body: body}
	resp, err := h.backendRequest(r, sandbox, call)
	if err != nil {
		return unloadAnswer{}, err
	}
	if resp.status != http.StatusOK {
		return unloadAnswer{}, fmt.Errorf("unload on %s answered %d", sandbox.Pod, resp.status)
	}
	var answer unloadAnswer
	if err := json.Unmarshal(resp.body, &answer); err != nil {
		return unloadAnswer{}, fmt.Errorf("unload on %s: %w", sandbox.Pod, err)
	}
	return answer, nil
}
