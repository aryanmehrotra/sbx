package spec

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	labelKey   = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9._-]{0,62}$`)
	labelValue = regexp.MustCompile(`^[a-zA-Z0-9._:/-]{0,128}$`)
)

const maxLabels = 10

// ValidateLabels checks a caller's own container labels. sbx finds its containers by label, so
// its own namespace is not the caller's to write, and neither is the engine's.
func ValidateLabels(labels map[string]string) error {
	if len(labels) > maxLabels {
		return fmt.Errorf("%d labels, more than %d", len(labels), maxLabels)
	}

	for k, v := range labels {
		lower := strings.ToLower(k)

		switch {
		case !labelKey.MatchString(k):
			return fmt.Errorf("label key %q: a letter, then letters, digits, '.', '_' or '-', at most 63", k)
		case strings.HasPrefix(lower, "sbx"), strings.HasPrefix(lower, "com.docker."),
			strings.HasPrefix(lower, "io.containerd."), strings.HasPrefix(lower, "org.opencontainers."),
			strings.HasPrefix(lower, "io.podman."), strings.HasPrefix(lower, "io.containers."),
			strings.HasPrefix(lower, "podman_"), strings.HasPrefix(lower, "traefik."),
			strings.HasPrefix(lower, "com.datadoghq."):
			return fmt.Errorf("label key %q is in a reserved namespace", k)
		case !labelValue.MatchString(v):
			return fmt.Errorf("label %s: value may hold letters, digits and . _ : / -, at most 128", k)
		}
	}

	return nil
}
