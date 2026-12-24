package provider

import (
	"fmt"
	"os"
	"strings"
	"unicode/utf8"
)

// envArgs hands a container's environment to the docker CLI in a file only its owner can read,
// so that no value is in the process list, or in an error that quotes the command. A value the
// file format cannot hold - a line break, invalid UTF-8, or a line past the CLI's reader - stays
// an argument. The caller calls done once the command has run.
func envArgs(env map[string]string) (args []string, done func(), err error) {
	done = func() {}

	var file strings.Builder

	for _, k := range SortedKeys(env) {
		line := k + "=" + env[k]
		if strings.ContainsAny(line, "\r\n\x00") || !utf8.ValidString(line) || len(line) >= 64<<10 ||
			strings.HasPrefix(k, "#") || strings.ContainsAny(k, " \t") {
			args = append(args, "-e", line)
			continue
		}

		file.WriteString(line + "\n")
	}

	if file.Len() == 0 {
		return args, done, nil
	}

	f, err := os.CreateTemp("", "sbx-env-*") // 0600
	if err != nil {
		return nil, done, fmt.Errorf("writing the environment file: %w", err)
	}

	done = func() { _ = os.Remove(f.Name()) }
	_, werr := f.WriteString(file.String())

	if cerr := f.Close(); werr == nil {
		werr = cerr
	}

	if werr != nil {
		done()
		return nil, func() {}, fmt.Errorf("writing the environment file: %w", werr)
	}

	return append(args, "--env-file", f.Name()), done, nil
}
