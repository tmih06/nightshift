package server

import (
	"fmt"
	"net/http"
	"strings"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func (s *Server) linkRoutes() []route {
	return []route{{
		method: http.MethodPost, pattern: "/v1/link/{worker}", public: true,
		handle: s.linkWorker,
	}}
}

func (s *Server) linkWorker(w http.ResponseWriter, r *http.Request) error {
	links, err := need(s.cfg.WorkerLinks, "worker links")
	if err != nil {
		return err
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return &apiError{status: http.StatusUnauthorized, code: v1.CodeUnauthorized, detail: "send the worker bearer token"}
	}
	var req v1.LinkRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if why := req.Problem(); why != "" {
		return invalid(why)
	}
	resp, authorized, err := links.Link(r.Context(), r.PathValue("worker"), token, req)
	if err != nil {
		if problemOf(err).Status == http.StatusNotFound {
			writeJSON(w, http.StatusOK, v1.LinkResponse{Messages: []v1.LinkMessage{}, Stop: true})
			return nil
		}
		return fmt.Errorf("worker link: %w", err)
	}
	if !authorized {
		return &apiError{status: http.StatusUnauthorized, code: v1.CodeUnauthorized, detail: "the worker token is not valid"}
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}
