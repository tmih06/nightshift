package server

import (
	"context"
	"errors"
	"net/http"

	v1 "github.com/tmih06/nightshift/api/v1"
)

type SandboxAccounts interface {
	SandboxAccounts(context.Context) ([]v1.SandboxAccount, error)
	AddSandboxAccount(context.Context, v1.SandboxAccountRequest) (v1.SandboxAccount, error)
	RemoveSandboxAccount(context.Context, string) error
	SandboxAccountUsage(context.Context, string) (v1.SandboxAccountUsage, error)
}

const sandboxAccountsPath = "/v1/sandbox-provider-accounts"

func (s *Server) sandboxAccountRoutes() []route {
	return []route{
		{method: http.MethodGet, pattern: sandboxAccountsPath, handle: s.listSandboxAccounts},
		{method: http.MethodPost, pattern: sandboxAccountsPath, handle: s.addSandboxAccount},
		{method: http.MethodDelete, pattern: sandboxAccountsPath + "/{id}", handle: s.removeSandboxAccount},
		{method: http.MethodGet, pattern: sandboxAccountsPath + "/{id}/usage", handle: s.sandboxAccountUsage},
	}
}

func (s *Server) listSandboxAccounts(w http.ResponseWriter, r *http.Request) error {
	accounts, err := need(s.cfg.SandboxAccounts, "sandbox provider accounts")
	if err != nil {
		return err
	}
	list, err := accounts.SandboxAccounts(r.Context())
	if err != nil {
		return sandboxAccountError(err)
	}
	writeJSON(w, http.StatusOK, list)
	return nil
}

func (s *Server) addSandboxAccount(w http.ResponseWriter, r *http.Request) error {
	accounts, err := need(s.cfg.SandboxAccounts, "sandbox provider accounts")
	if err != nil {
		return err
	}
	var input v1.SandboxAccountRequest
	if err := decode(r, &input); err != nil {
		return invalid("the body is not a sandbox provider account request")
	}
	if r.URL.Query().Get("validate") == "true" {
		if s.cfg.ValidateSandboxAccount == nil {
			return unavailable("provider credential validation is not enabled")
		}
		if err := s.cfg.ValidateSandboxAccount(r.Context(), input); err != nil {
			return invalid("the provider credential could not be verified; check the token and its usage permissions")
		}
	}
	account, err := accounts.AddSandboxAccount(r.Context(), input)
	if err != nil {
		return sandboxAccountError(err)
	}
	writeJSON(w, http.StatusCreated, account)
	return nil
}

func (s *Server) removeSandboxAccount(w http.ResponseWriter, r *http.Request) error {
	accounts, err := need(s.cfg.SandboxAccounts, "sandbox provider accounts")
	if err != nil {
		return err
	}
	if err := accounts.RemoveSandboxAccount(r.Context(), r.PathValue("id")); err != nil {
		return sandboxAccountError(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) sandboxAccountUsage(w http.ResponseWriter, r *http.Request) error {
	accounts, err := need(s.cfg.SandboxAccounts, "sandbox provider accounts")
	if err != nil {
		return err
	}
	usage, err := accounts.SandboxAccountUsage(r.Context(), r.PathValue("id"))
	if err != nil {
		return sandboxAccountError(err)
	}
	writeJSON(w, http.StatusOK, usage)
	return nil
}

func sandboxAccountError(err error) error {
	switch {
	case errors.Is(err, v1.ErrInvalidSandboxAccount):
		return invalid(v1.ErrInvalidSandboxAccount.Error())
	case errors.Is(err, v1.ErrSandboxAccountNotFound):
		return notFound(v1.ErrSandboxAccountNotFound.Error())
	default:
		return errors.New("sandbox provider account operation failed")
	}
}
