package v1

import (
	"errors"
	"time"
)

var (
	ErrInvalidSandboxAccount  = errors.New("invalid sandbox provider account")
	ErrSandboxAccountNotFound = errors.New("sandbox provider account not found")
)

type SandboxAccountRequest struct {
	Provider   string               `json:"provider"`
	Name       string               `json:"name"`
	Credential string               `json:"credential"`
	Policy     SandboxAccountPolicy `json:"policy,omitempty"`
}

type SandboxAccountPolicy struct {
	PaidFallback     bool     `json:"paidFallback,omitempty"`
	MaxConcurrent    int      `json:"maxConcurrent,omitempty"`
	MonthlyBudgetUSD *float64 `json:"monthlyBudgetUsd,omitempty"`
}

type SandboxAccount struct {
	ID       string               `json:"id"`
	Provider string               `json:"provider"`
	Name     string               `json:"name"`
	Policy   SandboxAccountPolicy `json:"policy,omitempty"`
}

type SandboxAccountUsage struct {
	Available      bool           `json:"available"`
	Meters         []SandboxMeter `json:"meters"`
	Cost           string         `json:"cost,omitempty"`
	Active         *int           `json:"active,omitempty"`
	MonthlyCostUSD *float64       `json:"monthlyCostUsd,omitempty"`
}

type SandboxMeter struct {
	Name    string     `json:"name"`
	Unit    string     `json:"unit"`
	Used    float64    `json:"used"`
	Limit   *float64   `json:"limit,omitempty"`
	ResetAt *time.Time `json:"resetAt,omitempty"`
}
