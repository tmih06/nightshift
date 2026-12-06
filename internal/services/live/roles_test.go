package live

import (
	"context"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// Every lead call reads the mapping, so a fresh read is served from memory
// and is a copy no caller can change under the next.
func TestAFreshRoleReadIsSharedNotRepeated(t *testing.T) {
	r := &Roles{loaded: true, read: time.Now(), roles: []v1.Role{{Name: "task", Agent: "a", Model: "m"}}}
	got, err := r.Roles(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("Roles = %v, %v", got, err)
	}
	got[0].Model = "changed"
	again, err := r.Roles(context.Background())
	if err != nil || again[0].Model != "m" {
		t.Errorf("a caller changed the kept mapping: %v, %v", again, err)
	}
}
