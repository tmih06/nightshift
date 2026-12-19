package v1

import "errors"

var (
	ErrInvalidSandboxAccount  = errors.New("invalid sandbox provider account")
	ErrSandboxAccountNotFound = errors.New("sandbox provider account not found")
)

type SandboxAccountRequest struct {
	Provider   string `json:"provider"`
	Name       string `json:"name"`
	Credential string `json:"credential"`
}

type SandboxAccount struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Name     string `json:"name"`
}

type SandboxAccountUsage struct {
	Available bool           `json:"available"`
	Meters    []SandboxMeter `json:"meters"`
}

type SandboxMeter struct {
	Name  string   `json:"name"`
	Unit  string   `json:"unit"`
	Used  float64  `json:"used"`
	Limit *float64 `json:"limit,omitempty"`
}
