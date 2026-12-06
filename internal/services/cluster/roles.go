package cluster

import (
	"context"
	"encoding/json"
	"fmt"
)

const (
	// RolesConfigMap holds the user's role mapping, the one place a lead's
	// role becomes an agent, model, and effort.
	RolesConfigMap = "nightshift-roles"
	rolesKey       = "roles.json"
)

// rolesManifest is the ConfigMap that keeps the mapping.
type rolesManifest struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Metadata   rolesMeta         `json:"metadata"`
	Data       map[string]string `json:"data"`
}

type rolesMeta struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// ReadRoles is the stored role mapping as JSON, or nil when the user has not
// set one.
func ReadRoles(ctx context.Context) ([]byte, error) {
	out, err := Kubectl(ctx, Namespace, "get", "configmap", RolesConfigMap, "--ignore-not-found",
		"-o", "jsonpath={.data.roles\\.json}")
	if err != nil {
		return nil, fmt.Errorf("read the role mapping: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// WriteRoles stores the role mapping, JSON, replacing any before it.
func WriteRoles(ctx context.Context, data []byte) error {
	manifest, err := json.Marshal(rolesManifest{
		APIVersion: "v1", Kind: "ConfigMap",
		Metadata: rolesMeta{Name: RolesConfigMap, Namespace: Namespace},
		Data:     map[string]string{rolesKey: string(data)},
	})
	if err != nil {
		return fmt.Errorf("encode the role mapping: %w", err)
	}
	if _, err := kubectlIn(ctx, Namespace, manifest, []string{"apply", "-f", "-"}); err != nil {
		return fmt.Errorf("store the role mapping: %w", err)
	}
	return nil
}
