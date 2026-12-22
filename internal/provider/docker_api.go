package provider

// A hand-rolled Docker Engine API client over the unix socket.
//
// The official SDK pulls in most of Moby to call a handful of endpoints, and this binary's
// whole argument is that it stays small enough to run unconditionally. A handful it is.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type dockerClient struct {
	http *http.Client
}

func newDockerClient(ep dockerEndpoint) *dockerClient {
	return &dockerClient{http: &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return ep.dial(ctx)
			},
			// Kept open for reuse, many of them. The default keeps two, so a burst of calls - a
			// hundred creates each thawing a container - dialled a fresh connection for nearly
			// every one, and on a VM-backed engine that dial crosses the VM's socket forward.
			MaxIdleConnsPerHost: 64,
			IdleConnTimeout:     90 * time.Second,
		},
		// Deliberately not zero: a hung docker socket must not wedge a wake forever.
		Timeout: 60 * time.Second,
	}}
}

func (d *dockerClient) do(ctx context.Context, method, path string, out any) error {
	return d.send(ctx, method, path, nil, out)
}

// send is do with a JSON body, which the exec endpoints need.
func (d *dockerClient) send(ctx context.Context, method, path string, body, out any) error {
	var rdr io.Reader

	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}

		rdr = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, rdr)
	if err != nil {
		return err
	}

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))

		return &apiError{status: resp.StatusCode,
			msg: fmt.Sprintf("docker %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(body)))}
	}

	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}

	return json.NewDecoder(resp.Body).Decode(out)
}

// apiError is a non-2xx answer. Its text is what callers have always matched on ("is not
// running", "already paused"); the status is for the ones that need to tell absent from broken.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

// inspect reads one container by name or id. Absent is (false, nil): a sandbox removed is an
// answer, not a failure.
//
// One container, where a list is every container: measured on colima, 2-6 ms for an inspect
// against 43-105 ms for a list of twenty, and 550-720 ms for twenty lists at once against 5 ms
// for twenty inspects. The API's GET and its readiness wait are on that path per sandbox.
func (d *dockerClient) inspect(ctx context.Context, name string) (container, bool, error) {
	var got struct {
		ID    string `json:"Id"`
		Name  string `json:"Name"`
		State struct {
			Status string `json:"Status"`
		} `json:"State"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}

	if err := d.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(name)+"/json", &got); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.status == http.StatusNotFound {
			return container{}, false, nil
		}

		return container{}, false, err
	}

	return container{ID: got.ID, Names: []string{got.Name}, State: got.State.Status, Labels: got.Config.Labels}, true, nil
}

// container is the slice of the API's container object this proxy actually reads.
type container struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`

	// Ports is what docker publishes for a running container: which port inside it each host
	// port reaches. Empty for a stopped one.
	Ports []containerPort `json:"Ports"`

	// NetworkSettings is each network a container is on; the gateway is empty for a stopped one.
	NetworkSettings struct {
		Networks map[string]struct {
			Gateway string `json:"Gateway"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

// containerPort is one entry of /containers/json's Ports.
type containerPort struct {
	PrivatePort int    `json:"PrivatePort"`
	PublicPort  int    `json:"PublicPort"`
	Type        string `json:"Type"`
}

func (c container) name() string {
	if len(c.Names) == 0 {
		return c.ID
	}

	return strings.TrimPrefix(c.Names[0], "/")
}

// list returns every container carrying the sandbox label, running or not. `all=1` is the
// load-bearing part: a stopped sandbox is precisely the one this proxy exists to wake.
func (d *dockerClient) list(ctx context.Context, label string) ([]container, error) {
	path := "/containers/json?all=1"

	// An empty label is every container rather than every container with a label whose name is
	// the empty string - which is what the filter would have asked for, and which matches
	// nothing. The neighbours view needs the machine, not our share of it.
	if label != "" {
		path += "&filters=" + url.QueryEscape(fmt.Sprintf(`{"label":["%s"]}`, label))
	}

	var cs []container
	if err := d.do(ctx, http.MethodGet, path, &cs); err != nil {
		return nil, err
	}

	return cs, nil
}

// health is the container's own opinion of whether it is serving.
//
// This exists because the obvious check - dial the published port - is a lie. Docker binds
// the host side of `-p` the instant the container starts, so a TCP connect succeeds against
// a MySQL that is still opening its data directory, and the client that gets spliced to it
// dies reading the initial handshake. Measured: the port answered in 139 ms; mysqld needed
// about a second more. Asking the container is the only honest question.
type health struct {
	State struct {
		Status string `json:"Status"`
		Health *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`

	Config struct {
		Healthcheck *struct {
			Test []string `json:"Test"`
		} `json:"Healthcheck"`
	} `json:"Config"`
}

// healthy reports whether the container is serving, and whether it could tell us at all.
// A container with no HEALTHCHECK returns ok=false, and the caller falls back to dialling.
func (d *dockerClient) healthy(ctx context.Context, id string) (serving, ok bool) {
	var h health
	if err := d.do(ctx, http.MethodGet, "/containers/"+id+"/json", &h); err != nil {
		// Not "undeclared": every caller reads that as nothing to wait for. An inspect that
		// failed - a stalled engine, a container that is gone - is a check that did not pass.
		return false, true
	}

	if h.State.Health == nil {
		return false, false
	}

	return h.State.Health.Status == "healthy", true
}

func (d *dockerClient) start(ctx context.Context, id string) error {
	err := d.do(ctx, http.MethodPost, "/containers/"+id+"/start", nil)
	// 304 is "already started", which is a race this proxy runs into by design when two
	// connections arrive at once. It is success.
	if err != nil && strings.Contains(err.Error(), "304") {
		return nil
	}

	return err
}

func (d *dockerClient) stop(ctx context.Context, id string, timeout time.Duration) error {
	secs := strconv.Itoa(int(timeout.Seconds()))

	err := d.do(ctx, http.MethodPost, "/containers/"+id+"/stop?t="+secs, nil)
	if err != nil && strings.Contains(err.Error(), "304") {
		return nil
	}

	return err
}

// exec runs a command inside a container over the API and returns its exit code.
//
// This is on the wake path. Probe used to shell out to `docker exec`, which is a process
// spawn plus the docker CLI's own startup - measured at about 150 ms - and the wake loop
// calls it repeatedly until the workload answers. So the published 191 ms wake was mostly
// this: not the container starting, but a CLI being started to ask whether it had.
//
// Three calls, because that is what the API requires: create the exec, start it, then read
// the exit code. The output is read and discarded - the exit code is the whole answer, and
// a health command's stdout is not something sbx has any business interpreting.
func (d *dockerClient) exec(ctx context.Context, id string, argv []string) (int, error) {
	var created struct {
		ID string `json:"Id"`
	}

	body := map[string]any{
		"AttachStdout": true,
		"AttachStderr": true,
		"Cmd":          argv,
	}

	if err := d.send(ctx, http.MethodPost, "/containers/"+id+"/exec", body, &created); err != nil {
		return 0, err
	}

	if created.ID == "" {
		return 0, fmt.Errorf("docker exec create returned no id")
	}

	// Detach=false, so this returns once the command has finished and its output is drained.
	// Detaching would mean polling for completion, which is the cost this is removing.
	if err := d.send(ctx, http.MethodPost, "/exec/"+created.ID+"/start",
		map[string]any{"Detach": false, "Tty": false}, nil); err != nil {
		return 0, err
	}

	var status struct {
		ExitCode int  `json:"ExitCode"`
		Running  bool `json:"Running"`
	}

	if err := d.do(ctx, http.MethodGet, "/exec/"+created.ID+"/json", &status); err != nil {
		return 0, err
	}

	// Running should be false by the time the start call returned. If docker says otherwise,
	// treat it as "not finished, so not yet a success" rather than reading a zero exit code
	// that has not been decided.
	if status.Running {
		return -1, nil
	}

	return status.ExitCode, nil
}

// healthCommand returns the check a container declares, as a shell command.
//
// From the same endpoint healthy() already uses, so asking costs one request on a unix
// socket rather than a `docker inspect` fork. That is why it is not cached: the previous
// version cached by container NAME, and names are reused - `sbx rm x && sbx create x` with
// an edited health command left the old one in the map, on the wake path, for the life of a
// daemon designed to run for weeks. A cache whose invalidation was reasoned about against a
// key that does not carry the property.
//
// The error is returned rather than folded into "none declared": the engine API stalled for about
// a minute during a Kata start, every inspect failed, and reading that as "no health check" made
// `sbx ready` report serving for a container that had exited.
func (d *dockerClient) healthCommand(ctx context.Context, id string) (string, bool, error) {
	var h health
	if err := d.do(ctx, http.MethodGet, "/containers/"+id+"/json", &h); err != nil {
		return "", false, err
	}

	if h.Config.Healthcheck == nil || len(h.Config.Healthcheck.Test) < 2 {
		return "", false, nil
	}

	test := h.Config.Healthcheck.Test

	// ["CMD-SHELL", "redis-cli ping"] or ["CMD", "redis-cli", "ping"].
	switch test[0] {
	case "CMD-SHELL":
		return test[1], true, nil
	case "CMD":
		return strings.Join(test[1:], " "), true, nil
	}

	return "", false, nil
}

// hostLimits is the part of a container's inspect document that carries its ceilings.
//
// Read from inspect rather than from stats because stats does not carry a CPU quota at all,
// and its memory limit is the host's own memory when nothing was capped - a number that looks
// like a limit and is not one. HostConfig has what was actually asked for, and says zero when
// nothing was.
type hostLimits struct {
	HostConfig struct {
		Memory   uint64 `json:"Memory"`
		NanoCpus int64  `json:"NanoCpus"`
	} `json:"HostConfig"`
}

// limits reads one container's ceilings. Same endpoint the health check uses, different
// corner of the same document.
// dockerInfo is the machine the containers are on, as docker sees it.
type dockerInfo struct {
	NCPU     int    `json:"NCPU"`
	MemTotal uint64 `json:"MemTotal"`
	Name     string `json:"Name"`
}

// info asks what the host has. Static in practice, so it is read once rather than polled.
func (d *dockerClient) info(ctx context.Context) (dockerInfo, error) {
	var i dockerInfo

	err := d.do(ctx, http.MethodGet, "/info", &i)

	return i, err
}

func (d *dockerClient) limits(ctx context.Context, id string) (hostLimits, error) {
	var h hostLimits

	err := d.do(ctx, http.MethodGet, "/containers/"+id+"/json", &h)

	return h, err
}

// update changes a container's ceilings in place.
//
// MemorySwap is sent as -1, unlimited, rather than left out. Docker's default when a memory
// limit is set without one is twice the limit, so a service that reached its ceiling would be
// swapped rather than stopped - and on a laptop that is the failure everybody hates, where
// nothing is broken and everything is slow. Unlimited swap keeps the ceiling meaning what it
// says: memory is capped, and going over it is an OOM the reader can see.
func (d *dockerClient) update(ctx context.Context, id string, nanoCPUs int64, memBytes uint64) error {
	body := struct {
		NanoCpus   int64  `json:"NanoCpus"`
		Memory     uint64 `json:"Memory"`
		MemorySwap int64  `json:"MemorySwap"`
	}{NanoCpus: nanoCPUs, Memory: memBytes, MemorySwap: -1}

	// A cleared memory ceiling has no swap ceiling either, and -1 against a zero limit is
	// what docker rejects.
	if memBytes == 0 {
		body.MemorySwap = 0
	}

	return d.send(ctx, http.MethodPost, "/containers/"+id+"/update", body, nil)
}

// statsSample is the part of docker's stats document this needs. The endpoint returns a large
// object; naming four fields keeps the parse cheap and stops an unrelated schema change from
// breaking it.
type statsSample struct {
	CPU struct {
		Usage struct {
			Total uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		System     uint64 `json:"system_cpu_usage"`
		OnlineCPUs int    `json:"online_cpus"`
	} `json:"cpu_stats"`

	Memory struct {
		Usage uint64 `json:"usage"`
		Limit uint64 `json:"limit"`
		Stats struct {
			InactiveFile uint64 `json:"inactive_file"`
		} `json:"stats"`
	} `json:"memory_stats"`
}

// stats takes one sample for one container.
//
// one-shot=true is what makes this cheap. Without it the daemon takes two samples a second
// apart so it can compute a rate itself, which for a dashboard refreshing every second means
// every refresh is a second late. The caller computes the rate from consecutive samples
// instead, which is the same arithmetic against an interval it actually knows.
func (d *dockerClient) stats(ctx context.Context, id string) (statsSample, error) {
	var s statsSample

	err := d.do(ctx, http.MethodGet, "/containers/"+id+"/stats?stream=false&one-shot=true", &s)

	return s, err
}

// exitState reads one container's last state: status, exit code, OOM kill and the engine's own
// error (an OCI start failure lands there, not in the container's logs).
func (d *dockerClient) exitState(ctx context.Context, name string) (ExitState, error) {
	var got struct {
		State struct {
			Status    string `json:"Status"`
			ExitCode  int    `json:"ExitCode"`
			OOMKilled bool   `json:"OOMKilled"`
			Error     string `json:"Error"`
			StartedAt string `json:"StartedAt"`
		} `json:"State"`
	}

	if err := d.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(name)+"/json", &got); err != nil {
		return ExitState{}, err
	}

	st := got.State

	started, _ := time.Parse(time.RFC3339Nano, st.StartedAt) // zero when absent or unparsable

	return ExitState{Status: st.Status, ExitCode: st.ExitCode, OOMKilled: st.OOMKilled, Error: st.Error,
		StartedAt: started}, nil
}
