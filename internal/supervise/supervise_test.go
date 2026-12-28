package supervise

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aryanmehrotra/sbx/internal/fc"
	"github.com/aryanmehrotra/sbx/internal/osbclient"
)

const specJSON = `{
  "name": "job-1",
  "create": {
    "image": {"uri": "img:1"},
    "env": {"PLAIN": "yes"},
    "networkPolicy": {"defaultAction": "deny"},
    "credentialProxy": {"enabled": true},
    "extensions": {"sbx.isolation": "gvisor"}
  },
  "secretEnv": ["SIGNING_KEY"],
  "vault": {"credentials": [{"name": "t", "fromEnv": "API_TOKEN"}], "bindings": [{"name": "b"}]}
}`

func TestSpecRefusesWhatItDoesNotUnderstand(t *testing.T) {
	for name, edit := range map[string][2]string{
		"unknown field":        {`"name": "job-1",`, `"name": "job-1", "egres": [],`},
		"unknown create field": {`"env":`, `"volumes": [], "env":`},
		"no network policy":    {`"networkPolicy": {"defaultAction": "deny"},`, ``},
		"vault without proxy":  {`"credentialProxy": {"enabled": true},`, ``},
		"hidden and readable":  {`["SIGNING_KEY"]`, `["API_TOKEN"]`},
		"not a variable name":  {`["SIGNING_KEY"]`, `["A B"]`},
		"name with a slash":    {`"job-1"`, `"../job"`},
		"image with no uri":    {`{"uri": "img:1"}`, `{}`},
		"no isolation tier":    {`"sbx.isolation": "gvisor"`, ``},
		"unknown profile":      {`"create":`, `"hardening":"future","create":`},
		"wrong tier":           {`"gvisor"`, `"container", "sbx.hardening":"agent-v1"`},
		"empty extension":      {`"gvisor"`, `"gvisor","sbx.hardening":""`},
	} {
		if _, err := LoadSpec(strings.NewReader(strings.Replace(specJSON, edit[0], edit[1], 1))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	if _, err := LoadSpec(strings.NewReader(specJSON)); err != nil {
		t.Fatal(err)
	}
}

func TestReadEnvTakesValuesAsTheyAre(t *testing.T) {
	spec, err := LoadSpec(strings.NewReader(specJSON))
	if err != nil {
		t.Fatal(err)
	}

	read := func(body string) (map[string]string, error) {
		p := filepath.Join(t.TempDir(), "env")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		return spec.ReadEnv(p)
	}

	const odd = `a"b\c$(id);'x' =y `

	got, err := read("SIGNING_KEY=" + odd + "\nAPI_TOKEN=tok\n")
	if err != nil || got["SIGNING_KEY"] != odd {
		t.Fatalf("got %q, %v", got["SIGNING_KEY"], err)
	}

	for name, body := range map[string]string{
		"a value with a newline": "SIGNING_KEY=ab\ncd-secret\nAPI_TOKEN=tok\n",
		"a variable not asked":   "SIGNING_KEY=a\nAPI_TOKEN=t\nLD_PRELOAD=x\n",
		"set twice":              "SIGNING_KEY=a\nAPI_TOKEN=t\nAPI_TOKEN=u\n",
		"missing":                "SIGNING_KEY=a\n",
	} {
		_, err := read(body)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "cd-secret") {
			t.Errorf("%s: the error quotes the line: %v", name, err)
		}
	}
}

type fakeAPI struct {
	mu        sync.Mutex
	calls     []string
	created   osbclient.CreateRequest
	exists    bool
	vaultLost bool
	vaultErr  string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	path := strings.TrimPrefix(r.URL.Path, "/v1")
	f.calls = append(f.calls, r.Method+" "+path)

	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}

	running := map[string]any{"id": "sb1", "status": map[string]any{"state": "Running"}}

	switch {
	case r.Method == "GET" && path == "/sandboxes":
		items := []any{}
		if f.exists {
			items = append(items, running)
		}

		reply(200, map[string]any{"items": items})
	case r.Method == "POST" && path == "/sandboxes":
		_ = json.NewDecoder(r.Body).Decode(&f.created)
		f.exists = true
		reply(202, running)
	case r.Method == "DELETE":
		f.exists = false
		w.WriteHeader(204)
	case strings.HasSuffix(path, "credential-vault") && r.Method == "POST":
		if f.vaultErr != "" {
			reply(400, map[string]any{"code": "BAD", "message": f.vaultErr})
			return
		}

		reply(201, map[string]any{})
	case strings.HasSuffix(path, "credential-vault"):
		if f.vaultLost {
			reply(409, map[string]any{"code": "notReady"})
			return
		}

		reply(200, map[string]any{})
	default:
		reply(200, running)
	}
}

func (f *fakeAPI) has(call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, c := range f.calls {
		if c == call {
			return true
		}
	}

	return false
}

type fakeHost struct {
	said bytes.Buffer

	mu       sync.Mutex
	runtime  string
	controls string
	noGuard  bool
	notHeld  bool
	imageEnv string
	// unguarded makes the guard check fail once the program is running.
	unguarded bool
	exit      string
	hang      bool
	ran       []string
}

func (h *fakeHost) Command(ctx context.Context, name string, args ...string) (string, error) {
	line := name + " " + strings.Join(args, " ")

	h.mu.Lock()
	h.ran = append(h.ran, line)
	h.mu.Unlock()

	switch {
	case strings.HasPrefix(line, "docker image inspect") && strings.Contains(line, ".Config.Env"):
		return h.imageEnv, nil
	case strings.HasPrefix(line, "docker image inspect"):
		return `["/entry"]|||["serve"]`, nil
	case strings.HasPrefix(line, "docker ps"):
		return "ctr1", nil
	case strings.HasPrefix(line, "docker inspect") && strings.Contains(line, "json .HostConfig"):
		return h.controls, nil
	case strings.HasPrefix(line, "docker inspect") && strings.Contains(line, ".Config.Env"):
		if h.notHeld {
			return `["PATH=/bin"]`, nil
		}

		return `["SBX_EXECD_HOLD=signal"]`, nil
	case strings.HasPrefix(line, "docker inspect") && strings.Contains(line, ".Config.Labels"):
		return `{"sbx.egress.gateway":"172.30.0.1","sbx.egress.stat":""}`, nil
	case strings.HasPrefix(line, "docker inspect"):
		return h.runtime, nil
	case strings.HasPrefix(line, "docker network inspect"):
		return "172.30.0.1|false|br-x|0123456789abcdef", nil
	case strings.HasPrefix(line, "docker wait"):
		if h.hang {
			<-ctx.Done()

			return "", ctx.Err()
		}

		return h.exit, nil
	}

	return "", nil
}

func (h *fakeHost) Stream(context.Context, io.Writer, io.Writer, string, ...string) error { return nil }

func (h *fakeHost) ReadFile(string) (string, error) { return "", os.ErrNotExist }

func (h *fakeHost) started() bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	for _, l := range h.ran {
		if strings.HasPrefix(l, "docker kill -s USR2") {
			return true
		}
	}

	return false
}

func run(t *testing.T, api *fakeAPI, host *fakeHost, edit func(*Spec)) (int, error) {
	t.Helper()

	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)

	client, err := osbclient.New(srv.URL, "key")
	if err != nil {
		t.Fatal(err)
	}

	spec, err := LoadSpec(strings.NewReader(specJSON))
	if err != nil {
		t.Fatal(err)
	}

	if edit != nil {
		edit(&spec)
	}

	r := &Runner{Client: client, Host: host, Stdout: io.Discard, Stderr: &host.said, Tick: 5 * time.Millisecond, GuardTries: 2,
		Guarded: func(_ context.Context, b fc.EgressBridge) (bool, error) {
			return !host.noGuard && !(host.unguarded && host.started()) && b.Iface == "br-x" && !b.NoDoor, nil
		}}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	return r.Run(ctx, spec, map[string]string{"SIGNING_KEY": "sk", "API_TOKEN": "tok-secret"})
}

func TestRunReturnsTheProgramsStatusAndDeletesTheSandbox(t *testing.T) {
	api, host := &fakeAPI{}, &fakeHost{runtime: "runsc", exit: "7"}

	status, err := run(t, api, host, nil)
	if err != nil || status != 7 {
		t.Fatalf("status %d, %v", status, err)
	}

	if got := host.said.String(); !strings.Contains(got, "sbx: job-1 is running\n") {
		t.Errorf("no running line: %q", got)
	}

	if api.exists {
		t.Error("the sandbox is still there")
	}

	req := api.created
	if req.Env["SIGNING_KEY"] != "sk" || req.Env["PLAIN"] != "yes" || req.Env["API_TOKEN"] != "" {
		t.Errorf("env = %v", req.Env)
	}

	if n := len(req.Entrypoint); n != 6 || req.Entrypoint[4] != "/entry" || req.Entrypoint[5] != "serve" ||
		req.Extensions["sbx.hold"] != "signal" {
		t.Errorf("entrypoint = %q", req.Entrypoint)
	}

	if req.Metadata[metadataKey] != "job-1" {
		t.Errorf("metadata = %v", req.Metadata)
	}
}

func TestProgramNeverStartsInAnUnverifiedSandbox(t *testing.T) {
	for name, tc := range map[string]struct {
		api  *fakeAPI
		host *fakeHost
	}{
		"wrong runtime":         {&fakeAPI{}, &fakeHost{runtime: "runc", exit: "0"}},
		"no host guard":         {&fakeAPI{}, &fakeHost{runtime: "runsc", noGuard: true, exit: "0"}},
		"not held":              {&fakeAPI{}, &fakeHost{runtime: "runsc", notHeld: true, exit: "0"}},
		"image forges the hold": {&fakeAPI{}, &fakeHost{runtime: "runsc", imageEnv: `["SBX_EXECD_HOLD=signal"]`, exit: "0"}},
		"vault refused":         {&fakeAPI{vaultErr: "bad value tok-secret"}, &fakeHost{runtime: "runsc", exit: "0"}},
	} {
		_, err := run(t, tc.api, tc.host, nil)

		switch {
		case err == nil:
			t.Errorf("%s: no error", name)
		case strings.Contains(err.Error(), "tok-secret"):
			t.Errorf("%s: the error holds the secret: %v", name, err)
		}

		if tc.host.started() {
			t.Errorf("%s: the program was started", name)
		}

		if tc.api.exists {
			t.Errorf("%s: the sandbox is still there", name)
		}
	}
}

func TestALostVaultEndsTheRun(t *testing.T) {
	api := &fakeAPI{vaultLost: true}

	_, err := run(t, api, &fakeHost{runtime: "runsc", hang: true}, nil)
	if err == nil || !strings.Contains(err.Error(), "vault is gone") || api.exists {
		t.Fatalf("err %v, exists %v", err, api.exists)
	}
}

func TestARunPastItsLimitIsDeleted(t *testing.T) {
	api := &fakeAPI{}

	status, err := run(t, api, &fakeHost{runtime: "runsc", hang: true}, func(s *Spec) { s.TimeoutSeconds = 1 })
	if status != TimedOut || err == nil || errors.Is(err, context.Canceled) || api.exists {
		t.Fatalf("status %d, err %v, exists %v", status, err, api.exists)
	}

	if api.created.Timeout == nil || *api.created.Timeout != 121 {
		t.Errorf("the server's own expiry was not set: %v", api.created.Timeout)
	}
}

func TestAnEarlierRunsSandboxIsRemovedFirst(t *testing.T) {
	api := &fakeAPI{exists: true}

	if _, err := run(t, api, &fakeHost{runtime: "runsc", exit: "0"}, nil); err != nil {
		t.Fatal(err)
	}

	if !api.has("DELETE /sandboxes/sb1") || api.calls[1] != "DELETE /sandboxes/sb1" {
		t.Errorf("calls = %v", api.calls)
	}
}

func TestARunThatLosesItsHostGuardEnds(t *testing.T) {
	api := &fakeAPI{}

	host := &fakeHost{runtime: "runsc", unguarded: true, hang: true}
	_, err := run(t, api, host, nil)
	if err == nil || !strings.Contains(err.Error(), "no longer guarded") || api.exists {
		t.Fatalf("err %v, exists %v", err, api.exists)
	}

	if !slices.Contains(host.ran, "docker rm -f ctr1") {
		t.Errorf("the container was left to the API: %q", host.ran)
	}
}

func TestMissingAgentControlsBlockVaultAndRelease(t *testing.T) {
	api, host := &fakeAPI{}, &fakeHost{runtime: "runsc", exit: "0"}
	_, err := run(t, api, host, func(s *Spec) { s.Create.Extensions["sbx.hardening"] = "agent-v1" })
	if err == nil || host.started() || api.exists || api.has("POST /sandboxes/sb1/egress/credential-vault") {
		t.Fatalf("expected cleanup before vault or release, error %v calls %v", err, api.calls)
	}
}

func TestAgentControlsBeforeRelease(t *testing.T) {
	const ok = `{"Privileged":false,"ReadonlyRootfs":true,"PidsLimit":256,"NanoCpus":1000000000,"Memory":536870912,"SecurityOpt":["no-new-privileges=true"],"Tmpfs":{"/tmp":"rw,exec,nosuid,nodev,mode=1777,size=1g"}}`
	for name, edit := range map[string][2]string{
		"success":            {},
		"privileged":         {"false", "true"},
		"missing privileged": {"Privileged", "Unknown"},
		"writable":           {"true", "false"},
		"unlimited":          {"256", "-1"},
		"too many":           {"256", "257"},
		"privilege gains":    {"privileges=true", "privileges=false"},
		"no scratch":         {"/tmp", "/other"},
		"no CPU":             {"1000000000", "0"},
		"no memory":          {"536870912", "0"},
		"wrong memory":       {"536870912", "1073741824"},
		"wrong CPU":          {"1000000000", "2000000000"},
		"wrong scratch":      {"size=1g", "size=2g"},
	} {
		t.Run(name, func(t *testing.T) {
			api, host := &fakeAPI{}, &fakeHost{runtime: "runsc", exit: "0", controls: strings.Replace(ok, edit[0], edit[1], 1)}
			_, err := run(t, api, host, func(s *Spec) {
				s.Hardening = "agent-v1"
				s.Create.ResourceLimits = map[string]string{"cpu": "1", "memory": "512Mi"}
			})
			want := name == "success"
			if (err == nil) != want || host.started() != want || api.has("POST /sandboxes/sb1/egress/credential-vault") != want ||
				api.exists || api.created.Extensions["sbx.hardening"] != "agent-v1" {
				t.Fatalf("unexpected launch or cleanup: %v, calls %v", err, api.calls)
			}
		})
	}
}
