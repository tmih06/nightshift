package egress

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// devinStatusFixture builds a GetUserStatusResponse the way the real service
// encodes it: response field 1 is user_status, inside it field 13 is the plan
// status carrying plan_info, the remaining percents, and the reset times.
func devinStatusFixture(plan string, dailyPct, weeklyPct, dailyReset, weeklyReset uint64) []byte {
	info := make([]byte, 0, 32)
	info = append(info, protoString(2, plan)...)
	status := make([]byte, 0, 96)
	status = append(status, protoBytes(1, info)...)
	add := func(num uint64, v uint64) {
		status = binary.AppendUvarint(status, num<<3)
		status = binary.AppendUvarint(status, v)
	}
	add(14, dailyPct)
	add(15, weeklyPct)
	add(17, dailyReset)
	add(18, weeklyReset)
	us := make([]byte, 0, len(status)+8)
	us = append(us, protoBytes(13, status)...)
	return protoBytes(1, us)
}

// devinModelsFixture builds a GetCliModelConfigs response: repeated field 1,
// each entry a variant with 1 its display name, 22 its alias, 23.23 the
// family's base alias, and 30.1 the family display name the picker groups by.
func devinModelsFixture(entries ...[2]string) []byte {
	out := make([]byte, 0, 64*len(entries))
	for _, e := range entries {
		entry := make([]byte, 0, 48)
		entry = append(entry, protoString(1, e[0]+" Medium")...)
		entry = append(entry, protoString(22, e[1]+"-medium")...)
		info := make([]byte, 0, 24)
		info = append(info, protoString(23, e[1])...)
		entry = append(entry, protoBytes(23, info)...)
		fam := make([]byte, 0, 24)
		fam = append(fam, protoString(1, e[0])...)
		entry = append(entry, protoBytes(30, fam)...)
		out = append(out, protoBytes(1, entry)...)
	}
	return out
}

func TestParseDevinUserStatusReadsTheWindows(t *testing.T) {
	const reset1 = 1796025600 // 2026-11-30 08:00:00 UTC
	const reset2 = 1796544000 // 2026-12-06 08:00:00 UTC
	var q AccountQuota
	if err := parseDevinUserStatus(devinStatusFixture("Max", 100, 62, reset1, reset2), &q); err != nil {
		t.Fatal(err)
	}
	if q.Plan != "Max" {
		t.Errorf("plan = %q, want Max", q.Plan)
	}
	if len(q.Windows) != 2 {
		t.Fatalf("windows = %+v, want daily and weekly", q.Windows)
	}
	daily, weekly := q.Windows[0], q.Windows[1]
	if daily.UsedPercent != 0 || daily.WindowMinutes != 1440 {
		t.Errorf("daily window = %+v, want 0%% used of a day", daily)
	}
	if weekly.UsedPercent != 38 || weekly.WindowMinutes != 10080 {
		t.Errorf("weekly window = %+v, want 38%% used of a week", weekly)
	}
	if daily.ResetsAt.Unix() != reset1 || weekly.ResetsAt.Unix() != reset2 {
		t.Errorf("resets = %v/%v, want the fixture times", daily.ResetsAt, weekly.ResetsAt)
	}
}

func TestParseDevinUserStatusRejectsJunk(t *testing.T) {
	var q AccountQuota
	if err := parseDevinUserStatus([]byte{1, 2, 3}, &q); err == nil {
		t.Error("junk parsed without an error")
	}
	if err := parseDevinUserStatus(protoBytes(1, []byte{8, 1}), &q); err == nil {
		t.Error("a user status with no plan parsed without an error")
	}
}

func TestParseDevinCliModelsListsThemInOrder(t *testing.T) {
	models, err := parseDevinCliModels(devinModelsFixture(
		[2]string{"SWE-2.1", "swe-2-1"},
		[2]string{"SWE-2.1", "swe-2-1"},
		[2]string{"SWE-2", "swe-2"},
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 {
		t.Fatalf("models = %+v, want 2: variants collapse into their family", models)
	}
	if models[0].ID != "swe-2-1" || models[0].Name != "SWE-2.1" {
		t.Errorf("first model = %+v", models[0])
	}
	if err := func() error {
		_, err := parseDevinCliModels([]byte{1, 2, 3})
		return err
	}(); err == nil {
		t.Error("junk parsed without an error")
	}
}

// The fetcher speaks the CLI's Connect RPC: protobuf body, Connect protocol
// header, the key in the Authorization header and at metadata field 3.
func TestFetchDevinSendsTheCLIsShape(t *testing.T) {
	var gotAuth, gotProto, gotCT string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotProto = r.Header.Get("Connect-Protocol-Version")
		gotCT = r.Header.Get("Content-Type")
		gotBody = make([]byte, r.ContentLength)
		if _, err := r.Body.Read(gotBody); err != nil && err.Error() != "EOF" {
			t.Errorf("read body: %v", err)
		}
		switch r.URL.Path {
		case "/status":
			const reset = 1796025600 // far enough ahead not to matter here
			if _, err := w.Write(devinStatusFixture("Max", 90, 100, reset, reset)); err != nil {
				t.Errorf("write: %v", err)
			}
		case "/models":
			if _, err := w.Write(devinModelsFixture([2]string{"SWE-2.1 Medium", "swe-2-1-medium"})); err != nil {
				t.Errorf("write: %v", err)
			}
		}
	}))
	defer srv.Close()
	qs := newQuotaStore(nil, nil, QuotaEndpoints{Devin: srv.URL + "/status", DevinModels: srv.URL + "/models"})
	acct := resolvedAccount{name: "one", value: "devin-session-token$abc"}
	var q AccountQuota
	if err := qs.fetchDevin(context.Background(), acct, &q); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer devin-session-token$abc" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if gotProto != "1" || gotCT != devinQuotaMediaType {
		t.Errorf("connect headers = %q/%q", gotProto, gotCT)
	}
	if key := protoStringAt(protoNested(gotBody, 1), 3); key != "devin-session-token$abc" {
		t.Errorf("metadata key = %q, want the credential at field 3", key)
	}
	if q.Plan != "Max" || len(q.Windows) != 2 {
		t.Errorf("quota = %+v", q)
	}
	models, err := qs.fetchDevinModels(context.Background(), acct)
	if err != nil || len(models) != 1 {
		t.Errorf("models = %+v err %v", models, err)
	}
	if err := qs.fetchDevin(context.Background(), acct, &q); err != nil {
		t.Fatal(err)
	}
}

// Every access-token secret the shipped proxy carries must answer quota:
// Devin went dark on the Accounts tab because its binding had no fetcher
// while the other three did.
func TestEveryShippedAccessTokenFetchesQuota(t *testing.T) {
	cfg := shippedPolicy(t)
	if len(cfg.Secrets) == 0 {
		t.Fatal("the shipped policy names no secrets")
	}
	found := 0
	for name := range cfg.Secrets {
		if !strings.HasSuffix(name, "_ACCESS_TOKEN") {
			continue
		}
		found++
		if !supportsQuotaFetch(name) {
			t.Errorf("%s is shipped but unsupported by the quota fetcher", name)
		}
	}
	if found < 4 {
		t.Errorf("found %d access-token secrets, want at least the four providers", found)
	}
}
