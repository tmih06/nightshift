package auth

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrUnknownMapping is the API's answer for a mapping that is not in the vault.
var ErrUnknownMapping = errors.New("no such custom mapping")

var (
	mappingNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,127}$`)
	mappingHostPattern = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
)

// SetMapping adds or replaces one user-defined credential mapping, and
// publishes. The egress proxy mirrors this validation; both reject the same
// input so a bad mapping never reaches the object in the first place, and a
// hand edit never goes live.
func (s *Service) SetMapping(ctx context.Context, m Mapping) error {
	m.Name = strings.TrimSpace(m.Name)
	if err := s.validateMapping(&m); err != nil {
		return err
	}
	return s.change(ctx, func() error {
		for i := range s.state.Mappings {
			if s.state.Mappings[i].Name == m.Name {
				s.state.Mappings[i] = m
				return nil
			}
		}
		s.state.Mappings = append(s.state.Mappings, m)
		return nil
	})
}

// RemoveMapping deletes the mapping name, and publishes.
func (s *Service) RemoveMapping(ctx context.Context, name string) error {
	return s.change(ctx, func() error {
		for i := range s.state.Mappings {
			if s.state.Mappings[i].Name == name {
				s.state.Mappings = append(s.state.Mappings[:i], s.state.Mappings[i+1:]...)
				return nil
			}
		}
		return fmt.Errorf("%w %q", ErrUnknownMapping, name)
	})
}

// validateMapping normalizes and checks one mapping. The rules are the egress
// proxy's: a name the vault or a provider already owns would shadow its keys,
// and a value carrying control characters could smuggle headers.
func (s *Service) validateMapping(m *Mapping) error {
	if !mappingNamePattern.MatchString(m.Name) {
		return fmt.Errorf("the name %q must be letters, digits, and underscores, starting with a letter", m.Name)
	}
	upper := strings.ToUpper(m.Name)
	for _, prefix := range []string{"REAL_", "POOL_", "LABEL_", "CUSTOM_"} {
		if strings.HasPrefix(upper, prefix) {
			return fmt.Errorf("the name %s is reserved for the vault's own keys", m.Name)
		}
	}
	for _, p := range s.providers {
		if m.Name == p.Info().Secret {
			return fmt.Errorf("the name %s is %s's secret", m.Name, p.Info().ID)
		}
	}
	if len(m.Value) == 0 || len(m.Value) > 1<<14 {
		return errors.New("the value must be between 1 and 16384 bytes")
	}
	if strings.TrimSpace(m.Value) != m.Value {
		return errors.New("the value must not start or end with whitespace")
	}
	for _, r := range m.Value {
		if r < 0x20 || r == 0x7f {
			return errors.New("the value must not carry control characters")
		}
	}
	if len(m.Hosts) == 0 || len(m.Hosts) > 8 {
		return errors.New("a mapping needs between 1 and 8 hosts")
	}
	for i, h := range m.Hosts {
		h = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(h, ".")))
		if !mappingHostPattern.MatchString(h) || h == "*" {
			return fmt.Errorf("%q is not a host name or a *.domain wildcard", h)
		}
		m.Hosts[i] = h
	}
	if len(m.Ports) > 8 {
		return errors.New("a mapping takes at most 8 ports")
	}
	for _, p := range m.Ports {
		if p <= 0 || p > 65535 {
			return fmt.Errorf("port %d is not a port", p)
		}
	}
	return nil
}
