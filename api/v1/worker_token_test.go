package v1

import (
	"strings"
	"testing"
)

func TestWorkerTokenProvesOnlyItsParent(t *testing.T) {
	token, err := WorkerToken("lead-1", "secret")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(token, "secret") {
		t.Fatal("the workers token contains the full token")
	}
	parent, ok := ParseWorkerToken(token, "secret")
	if !ok || parent != "lead-1" {
		t.Fatalf("ParseWorkerToken = %q, %v", parent, ok)
	}
	if _, ok := ParseWorkerToken(token, "other"); ok {
		t.Error("another secret accepted the token")
	}
	other, err := WorkerToken("lead-2", "secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ParseWorkerToken(other[:len(other)-1]+"A", "secret"); ok {
		t.Error("a changed token was accepted")
	}
	if _, err := WorkerToken("bad parent", "secret"); err == nil {
		t.Error("minted a token for an unsafe parent")
	}
}
