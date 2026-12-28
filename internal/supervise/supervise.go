// Package supervise runs one program in one sandbox from start to exit, for a service manager
// to restart. It is the part a shell script gets wrong: the request is built by a JSON encoder,
// secrets come from a file that is parsed and never sourced, nothing runs before the sandbox is
// verified, and the sandbox is deleted however the run ends.
package supervise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aryanmehrotra/sbx/internal/osbclient"
)

// Spec is what to run. It holds no secret value: those are in the env file.
type Spec struct {
	// Name identifies the run. A new run deletes any sandbox left under the same name.
	Name string `json:"name"`
	// Hardening is top-level so an older supervisor refuses a requirement it cannot verify.
	Hardening string `json:"hardening,omitempty"`
	// Create is the body of POST /v1/sandboxes. Its entrypoint, when absent, is the image's.
	Create osbclient.CreateRequest `json:"create"`
	// Args, when set, replaces the image's CMD and keeps its ENTRYPOINT.
	Args []string `json:"args,omitempty"`
	// SecretEnv names env-file entries copied into the sandbox's environment.
	SecretEnv []string `json:"secretEnv,omitempty"`
	// Vault names env-file entries the sandbox never sees: the egress proxy adds them.
	Vault *Vault `json:"vault,omitempty"`
	// TimeoutSeconds ends the run. Zero is no limit.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// Vault is the credential vault to load before the program starts.
type Vault struct {
	Credentials []Credential      `json:"credentials"`
	Bindings    []json.RawMessage `json:"bindings"`
}

// Credential takes its value from the env file.
type Credential struct {
	Name    string `json:"name"`
	FromEnv string `json:"fromEnv"`
}

var (
	nameRe = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9_.-]{0,61}[a-zA-Z0-9])?$`)
	envRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// LoadSpec reads a spec and refuses a field it does not know: a misspelled one would otherwise
// be a restriction the caller believes in and the sandbox does not have.
func LoadSpec(r io.Reader) (Spec, error) {
	var s Spec

	d := json.NewDecoder(r)
	d.DisallowUnknownFields()

	if err := d.Decode(&s); err != nil {
		return Spec{}, fmt.Errorf("reading the spec: %w", err)
	}

	return s, s.validate()
}

func (s Spec) validate() error {
	if _, err := s.hardening(); err != nil {
		return err
	}

	if !nameRe.MatchString(s.Name) {
		return fmt.Errorf("spec name %q: letters, digits, '.', '_' or '-', at most 63", s.Name)
	}

	if s.Create.Image == nil || s.Create.Image.URI == "" {
		return errors.New("spec create.image.uri is required")
	}

	if s.Create.NetworkPolicy == nil {
		return errors.New("spec create.networkPolicy is required: without one the sandbox has " +
			"unfiltered egress and there is no host guard to verify")
	}

	if s.Vault != nil && s.Create.CredentialProxy == nil {
		return errors.New("spec has a vault and create.credentialProxy is not set")
	}

	if s.Create.Extensions["sbx.isolation"] == "" {
		return errors.New(`spec create.extensions["sbx.isolation"] is required: gvisor, or container to ` +
			"share the host kernel on purpose")
	}

	for _, n := range s.envNames() {
		if !envRe.MatchString(n) {
			return fmt.Errorf("%q is not an environment variable name", n)
		}
	}

	if s.Vault != nil {
		for _, c := range s.Vault.Credentials {
			if slices.Contains(s.SecretEnv, c.FromEnv) {
				return fmt.Errorf("%s is both hidden in the vault and readable", c.FromEnv)
			}
		}
	}

	return nil
}

// envNames is every env-file entry the spec needs.
func (s Spec) envNames() []string {
	names := slices.Clone(s.SecretEnv)

	if s.Vault != nil {
		for _, c := range s.Vault.Credentials {
			names = append(names, c.FromEnv)
		}
	}

	return names
}

// ReadEnv parses NAME=value lines. Every line must be one the spec asked for and every one asked
// for must be there: a value holding a newline would otherwise arrive cut short, or as a second
// variable. The value is taken as it is, with no quoting or expansion.
func (s Spec) ReadEnv(path string) (map[string]string, error) {
	want := s.envNames()
	got := map[string]string{}

	if len(want) == 0 {
		return got, nil
	}

	if path == "" {
		return nil, errors.New("the spec needs secrets and no --env-file was given")
	}

	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("reading the env file: %w", err)
	}

	for i, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		name, value, ok := strings.Cut(line, "=")
		// The line is never quoted back: it may be part of a secret.
		if !ok || !slices.Contains(want, name) {
			return nil, fmt.Errorf("env file line %d is not a variable the spec asks for "+
				"(a value with a newline reads like this)", i+1)
		}

		if _, dup := got[name]; dup {
			return nil, fmt.Errorf("env file sets %s twice", name)
		}

		got[name] = value
	}

	for _, n := range want {
		if got[n] == "" {
			return nil, fmt.Errorf("env file has no value for %s", n)
		}
	}

	return got, nil
}

// pause sleeps unless the run is over.
func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (s Spec) hardening() (string, error) {
	profile := s.Hardening
	if ext, ok := s.Create.Extensions["sbx.hardening"]; ok {
		if ext == "" || (profile != "" && ext != profile) {
			return "", errors.New("empty or conflicting sbx.hardening")
		}

		profile = ext
	}

	if profile != "" && (profile != "agent-v1" || s.Create.Extensions["sbx.isolation"] != "gvisor") {
		return "", errors.New("hardening requires agent-v1 with gvisor")
	}

	return profile, nil
}
