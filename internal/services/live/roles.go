package live

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

// rolesTTL is how long a read of the mapping is reused. A lead's every tool
// call asks for it, and a sandbox's request can cause such a call, so reads
// of the cluster are shared; the user's own change ends the wait at once.
const rolesTTL = 3 * time.Second

// Roles is the user's mapping from roles to agents, kept in the cluster so a
// change reaches the next spawn without a restart.
type Roles struct {
	mu     sync.Mutex
	read   time.Time
	roles  []v1.Role
	loaded bool
}

// Roles is the current mapping: the user's, or the starting one before they
// set any.
func (r *Roles) Roles(ctx context.Context) ([]v1.Role, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loaded && time.Since(r.read) < rolesTTL {
		return append([]v1.Role(nil), r.roles...), nil
	}
	roles, err := call(ctx, func() ([]v1.Role, error) { return readRoles(ctx) })
	if err != nil {
		if r.loaded {
			return append([]v1.Role(nil), r.roles...), nil // the last good mapping beats none
		}
		return nil, err
	}
	r.roles, r.read, r.loaded = roles, time.Now(), true
	return append([]v1.Role(nil), roles...), nil
}

// SetRoles replaces the mapping.
func (r *Roles) SetRoles(ctx context.Context, roles []v1.Role) error {
	data, err := json.Marshal(v1.Roles{Roles: roles})
	if err != nil {
		return fmt.Errorf("encode the role mapping: %w", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := call(ctx, func() (struct{}, error) { return struct{}{}, cluster.WriteRoles(ctx, data) }); err != nil {
		return err
	}
	r.roles, r.read, r.loaded = append([]v1.Role(nil), roles...), time.Now(), true
	return nil
}

func readRoles(ctx context.Context) ([]v1.Role, error) {
	data, err := cluster.ReadRoles(ctx)
	if err != nil {
		return nil, fmt.Errorf("read roles: %w", err)
	}
	if data == nil {
		return checkout.DefaultWorkerRoles(), nil
	}
	var stored v1.Roles
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, fmt.Errorf("the stored role mapping is not JSON: %w", err)
	}
	if why := checkout.RolesProblem(stored); why != "" {
		return nil, fmt.Errorf("the stored role mapping is not valid: %s", why)
	}
	return stored.Roles, nil
}
