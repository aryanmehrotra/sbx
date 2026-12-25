package provider

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestEnvArgsKeepsValuesOutOfTheCommandLine(t *testing.T) {
	args, done, err := envArgs(map[string]string{"TOKEN": "s3cret value=x", "PEM": "a\nb"})
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(strings.Join(args, " "), "s3cret") {
		t.Errorf("the value is an argument: %q", args)
	}

	if !slices.Contains(args, "PEM=a\nb") {
		t.Errorf("a value the file cannot hold was dropped: %q", args)
	}

	path := args[slices.Index(args, "--env-file")+1]

	body, err := os.ReadFile(path)
	if err != nil || string(body) != "TOKEN=s3cret value=x\n" {
		t.Errorf("file = %q, %v", body, err)
	}

	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", st.Mode(), err)
	}

	done()

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("the file is still there")
	}
}
