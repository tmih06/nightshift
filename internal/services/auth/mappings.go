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

// RemoveMapping deletes the mapping name, and publishes. The name is
// trimmed as SetMapping trims it, so surrounding whitespace never strands a
// mapping.
func (s *Service) RemoveMapping(ctx context.Context, name string) error {
	name = strings.TrimSpace(name)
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
	if err := s.validateMappingName(m.Name); err != nil {
		return err
	}
	if err := validateMappingValue(m.Value); err != nil {
		return err
	}
	if err := validateMappingHosts(m.Hosts); err != nil {
		return err
	}
	return validateMappingPorts(m.Ports)
}

// validateMappingName checks the name against the pattern and the reserved
// spaces: the vault's own prefixes and every provider's secret key.
func (s *Service) validateMappingName(name string) error {
	if !mappingNamePattern.MatchString(name) {
		return fmt.Errorf("the name %q must be letters, digits, and underscores, starting with a letter", name)
	}
	upper := strings.ToUpper(name)
	for _, prefix := range []string{"REAL_", "POOL_", "LABEL_", "CUSTOM_"} {
		if strings.HasPrefix(upper, prefix) {
			return fmt.Errorf("the name %s is reserved for the vault's own keys", name)
		}
	}
	for _, p := range s.providers {
		if name == p.Info().Secret {
			return fmt.Errorf("the name %s is %s's secret", name, p.Info().ID)
		}
	}
	return nil
}

// validateMappingValue checks the key itself: bounded, unwrapped by
// whitespace, and free of control characters that could smuggle headers.
// Four bytes is the floor the proxy's scrubber keeps: anything shorter would
// swap upstream yet come back in replies unredacted.
func validateMappingValue(value string) error {
	if len(value) < 4 || len(value) > 1<<14 {
		return errors.New("the value must be between 4 and 16384 bytes; shorter could not be scrubbed from replies")
	}
	if strings.TrimSpace(value) != value {
		return errors.New("the value must not start or end with whitespace")
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return errors.New("the value must not carry control characters")
		}
	}
	return nil
}

// validateMappingHosts normalizes the host list in place and checks each
// entry: a host name or a *.domain wildcard, never a bare asterisk.
func validateMappingHosts(hosts []string) error {
	if len(hosts) == 0 || len(hosts) > 8 {
		return errors.New("a mapping needs between 1 and 8 hosts")
	}
	for i, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(h, ".")))
		if !mappingHostPattern.MatchString(h) || h == "*" {
			return fmt.Errorf("%q is not a host name or a *.domain wildcard", h)
		}
		hosts[i] = h
	}
	return nil
}

// validateMappingPorts bounds the port list.
func validateMappingPorts(ports []int) error {
	if len(ports) > 8 {
		return errors.New("a mapping takes at most 8 ports")
	}
	for _, p := range ports {
		if p <= 0 || p > 65535 {
			return fmt.Errorf("port %d is not a port", p)
		}
	}
	return nil
}
