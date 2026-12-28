package osb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aryanmehrotra/sbx/internal/egress"
	"github.com/aryanmehrotra/sbx/internal/execdctl"
	"github.com/aryanmehrotra/sbx/internal/history"
	"github.com/aryanmehrotra/sbx/internal/logs"
	"github.com/aryanmehrotra/sbx/internal/provider"
	"github.com/aryanmehrotra/sbx/internal/slotlock"
	"github.com/aryanmehrotra/sbx/internal/spec"
)

// service is the one service every API sandbox has. One, because an OpenSandbox sandbox is one
// container; named, because every sbx command addresses a service by name.
const service = "sandbox"

// plan is a validated create request: everything provisioning needs, and nothing it would have
// to check again.
type plan struct {
	rec    record
	env    map[string]string // held in memory only: env is where people put secrets
	cpu    string
	memory string
	gpus   string
	onIdle string
	// idle is the service's idle override: "never" for a sandbox the daemon must leave running.
	idle string
	// hold keeps execd from starting the entrypoint until the host releases it.
	hold bool
	// labels are the caller's own container labels.
	labels map[string]string

	// egressPolicy is the networkPolicy the sandbox starts with; nil is no filter at all.
	egressPolicy *egress.Policy

	// egressEnv are the OPENSANDBOX_EGRESS_* the caller set for the sidecar: accepted and
	// recorded, not applied - see egressenv.go.
	egressEnv map[string]string

	// credentialProxy is credentialProxy.enabled: this sandbox may hold a credential vault, and
	// its filter has to be one this daemon hosts (credvault.go).
	credentialProxy bool

	// volumes are the caller's `volumes`, already allowed; claims are the pvc ones, which the
	// create call makes exist before answering.
	volumes []spec.VolumeMount
	claims  []pvcJSON

	// localImage is an image that only exists on this engine - a snapshot's commit - so a
	// pull would ask a registry for something no registry has.
	localImage bool

	// iso is the tier the sandbox runs at, from extensions["sbx.isolation"], and container when
	// nothing asked. Held here rather than read from the request again at the create, because
	// the create happens in the background after the call has answered 202, and the request is
	// the one thing that is not refusable by then.
	iso            provider.Isolation
	agentHardening bool
}

// create validates synchronously and provisions in the background: 202 with Pending, then
// Running once execd answers through the address the caller will be given.
func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var req createRequest

	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err == nil {
		err = json.Unmarshal(raw, &req)
	}

	if err != nil {
		writeErr(w, http.StatusBadRequest, "SANDBOX::INVALID_PARAMETER", "the body is not a CreateSandboxRequest: "+err.Error())
		return
	}

	pl, status, code, msg := s.validate(req)
	if status != 0 {
		writeErr(w, status, code, msg)
		return
	}

	if s.fromPool(w, r, raw, req, pl) {
		return
	}

	// After the pool: a request with volumes is never poolable (poolFields), so a claim needs
	// none, and only the cold path creates them.
	//
	// Side effects only from here on, once nothing in the request can still be refused - and
	// each undone if a later step fails, since no sandbox will ever own what a failed create
	// made, and so nothing would ever remove it.
	created, owned, verr := s.ensureClaims(r.Context(), pl.claims)
	if verr != nil {
		writeErr(w, verr.status, verr.code, verr.msg)
		return
	}

	rmDirs, verr := s.makeHostDirs(pl.volumes)
	if verr != nil {
		s.removeVolumes(r.Context(), created)
		writeErr(w, verr.status, verr.code, verr.msg)

		return
	}

	pl.rec.OwnedVolumes = owned

	accepted := pl.rec // &pl.rec is the live record from the next line on

	s.mu.Lock()
	s.recs[accepted.ID] = &pl.rec
	s.mu.Unlock()

	if err := s.persist(accepted.ID); err != nil {
		s.mu.Lock()
		delete(s.recs, accepted.ID)
		s.mu.Unlock()

		s.removeVolumes(r.Context(), created)
		rmDirs()

		writeErr(w, http.StatusInternalServerError, "SANDBOX::INTERNAL_ERROR",
			fmt.Sprintf("could not record the sandbox under %s: %v", s.store.dir, err))

		return
	}

	s.trace.begin(accepted.ID)

	ctx, cancel := context.WithCancel(s.base)

	s.mu.Lock()
	s.provisioning[accepted.ID] = cancel
	s.mu.Unlock()

	s.history(history.Record{Kind: "event", Sandbox: accepted.ID, Event: "created", Actor: "osb",
		Message: "image " + accepted.Image})

	done := make(chan struct{})

	s.wg.Add(1)

	go func() {
		defer s.wg.Done()
		defer cancel()
		defer close(done)

		s.provision(ctx, pl)
	}()

	s.answerCreate(w, r, accepted, done)
}

// answerCreate holds the response until provisioning finishes or createWait runs out, then
// answers with whatever state the sandbox is in. Always 202: the spec's create status, and a
// client that reads the body sees Running or Pending either way.
func (s *Server) answerCreate(w http.ResponseWriter, r *http.Request, accepted record, done <-chan struct{}) {
	id := accepted.ID

	if s.createWait > 0 {
		t := time.NewTimer(s.createWait)

		select {
		case <-done:
		case <-t.C:
		case <-r.Context().Done():
		}

		t.Stop()
	}

	// A DELETE during the wait removed the record; the sandbox was still accepted, so the
	// caller gets what it was accepted as, and its next GET says it is gone.
	rec, ok := s.snapshot(id)
	if !ok {
		rec = accepted
	}
	resp := render(rec, nil, false)

	// render checks Running against the container, and this path has none to hand: it has
	// just watched execd answer through the wake port, which is a stronger claim than a list.
	if rec.State == stateRunning {
		at := rec.LastTransitionAt
		resp.Status = statusJSON{State: stateRunning, LastTransitionAt: &at}
	}

	s.trace.mark(id, "create answered "+resp.Status.State)

	w.Header().Set("Location", "/v1/sandboxes/"+id)
	writeJSON(w, http.StatusAccepted, resp)
}

// validate turns a request into a plan, or into the refusal the spec prescribes. Everything that
// can be known before anything is created is known here, so a bad request is a 400 now rather
// than a Failed sandbox a poll later. That includes the host facts a provider can answer without
// a sandbox - whether it hosts its own egress filters (credentialProxy) and whether it can give
// a sandbox the isolation tier that was asked for; it creates nothing either way.
func (s *Server) validate(req createRequest) (plan, int, string, string) {
	bad := func(msg string, args ...any) (plan, int, string, string) {
		return plan{}, http.StatusBadRequest, "SANDBOX::INVALID_PARAMETER", fmt.Sprintf(msg, args...)
	}

	later := func(what, why string) (plan, int, string, string) {
		return plan{}, http.StatusNotImplemented, "SANDBOX::API_NOT_SUPPORTED",
			fmt.Sprintf("%s is not supported by this sbx: %s", what, why)
	}

	if _, err := s.inspector(); err != nil {
		return plan{}, http.StatusNotImplemented, "SANDBOX::API_NOT_SUPPORTED", err.Error()
	}

	// First, before any "not supported yet": these refusals are about the request itself, and
	// upstream answers them with 400 whatever else the request asks for - including a
	// credentialProxy this server would otherwise refuse with 501.
	sandboxEnv, egressEnv, err := splitEgressEnv(req.Env)
	if err != nil {
		return bad("%v", err)
	}

	credentialProxy, err := credentialProxyRequest(req.CredentialProxy)
	if err != nil {
		return bad("%v", err)
	}

	if credentialProxy && egressEnv[egressSSLInsecure] != "" {
		return bad("%s cannot be set when credentialProxy is enabled: the credential proxy "+
			"terminates TLS, and turning off upstream certificate checks there would hand "+
			"injected credentials to any server that answers", egressSSLInsecure)
	}

	sources := 0
	for _, set := range []bool{req.Image != nil, req.SnapshotID != "", req.TemplateID != ""} {
		if set {
			sources++
		}
	}

	if sources > 1 {
		return bad("give exactly one of image, snapshotId or templateId - they each say what " +
			"the sandbox runs")
	}

	var from source

	switch {
	case req.TemplateID != "":
		if f := templateRejects(req); f != "" {
			return bad("%s cannot be set when creating from a template: the template fixes the "+
				"workload (image, entrypoint, resources); only timeout, metadata, networkPolicy "+
				"and extensions go with templateId", f)
		}

		if req.Timeout == nil {
			return bad("timeout is required when creating from a template")
		}

		t, ok := s.tpl(req.TemplateID)
		if !ok || t.Phase != tplSucceeded {
			why := "does not exist - GET /v1/templates lists them"
			if ok {
				why = "is " + t.Phase + ", and only a Succeeded template can create sandboxes"
				if t.Message != "" {
					why += " (" + t.Message + ")"
				}
			}

			return plan{}, http.StatusNotFound, "FSB::TEMPLATE_NOT_FOUND",
				fmt.Sprintf("template %q %s", req.TemplateID, why)
		}

		req.Image = &imageSpec{URI: t.RunImage}
		req.Entrypoint = t.Entrypoint
		req.ResourceLimits = t.ResourceLimits
		from = source{templateID: t.ID, snapshotID: t.SnapshotID, local: true}

		if len(req.Entrypoint) == 0 {
			req.Entrypoint = defaultRestoreEntrypoint
		}
	case req.SnapshotID != "":
		sr, ok := s.snap(req.SnapshotID)
		if !ok {
			return plan{}, http.StatusNotFound, "SNAPSHOT::NOT_FOUND",
				fmt.Sprintf("no snapshot %q - GET /v1/snapshots lists them", req.SnapshotID)
		}

		if sr.State != snapReady {
			return plan{}, http.StatusConflict, "SNAPSHOT::NOT_READY",
				fmt.Sprintf("snapshot %s is %s; only a Ready snapshot can be restored", sr.ID, sr.State)
		}

		req.Image = &imageSpec{URI: sr.Image}
		from = source{snapshotID: sr.ID, local: true}

		if len(req.Entrypoint) == 0 {
			req.Entrypoint = defaultRestoreEntrypoint
		}
	}

	switch {
	case req.Extensions["poolRef"] != "":
		return later("server-side pools (extensions.poolRef)", unbuilt)
	case req.Image == nil || strings.TrimSpace(req.Image.URI) == "":
		return bad("image.uri is required - for example {\"image\": {\"uri\": \"python:3.11-slim\"}}")
	case len(req.Image.Auth) > 0 && string(req.Image.Auth) != "null":
		return later("registry credentials in image.auth (log in with `docker login` on this "+
			"machine and omit them)", unbuilt)
	case req.SecureAccess:
		return later("secureAccess", unbuilt)
	case present(req.Lifecycle):
		return later("lifecycle hooks", unbuilt)
	case req.Extensions["access.renew.extend.seconds"] != "":
		return later("renew-on-access (extensions[\"access.renew.extend.seconds\"])", unbuilt)
	}

	policy, err := createPolicy(req.NetworkPolicy)
	if err != nil {
		var refused *egress.Error
		if errors.As(err, &refused) {
			return plan{}, http.StatusBadRequest, "SANDBOX::" + refused.Code, refused.Message
		}

		return bad("networkPolicy: %v", err)
	}

	if policy != nil && s.egress == nil {
		return later("networkPolicy (this sbx serve has no egress control)", "it needs a daemon with egress control")
	}

	if credentialProxy {
		// Upstream refuses this too (api/schema.py: "credentialProxy.enabled requires
		// networkPolicy"), and for the same reason: the credential is added by the egress filter,
		// and the filter is what a policy creates. Without one there is nothing in the path to
		// add anything, so the sandbox would run with no credential protection at all.
		if policy == nil {
			return bad("credentialProxy needs a networkPolicy: the credential is added by the " +
				"egress filter, and a sandbox created without a policy has no filter. Create it " +
				"with one - \"networkPolicy\": {\"defaultAction\": \"deny\", \"egress\": " +
				"[{\"action\": \"allow\", \"target\": \"api.example.com\"}]} - naming the hosts " +
				"the bindings will cover")
		}

		if s.credentials == nil {
			return later("credentialProxy (this sbx serve has no credential vault)",
				"it needs a daemon that hosts egress filters itself")
		}

		// The one host question a vault turns on, asked of the provider rather than probed from
		// here (DECISIONS, "Capabilities are negotiated, not stubbed"): which form of filter this
		// machine gives a sandbox is the provider's to say, and a provider that can say it
		// without a sandbox can say it now. So a host that can never honour credentialProxy is a
		// 400 on the create, not a create the caller has to burn to be told.
		//
		// refuseWithoutAHostedFilter still runs after the provider has chosen a form, and that
		// is the guarantee - a vault is only ever opened where the daemon hosts the filter. This
		// is the error, not a replacement for it.
		if h, ok := s.p.(provider.FilterHoster); ok {
			if err := h.HostsEgressFilters(); err != nil {
				return bad("credentialProxy cannot be honoured on this machine: %v", err)
			}
		}
	}

	mounts, claims, verr := s.parseVolumes(req.Volumes)
	if verr != nil {
		return plan{}, verr.status, verr.code, verr.msg
	}

	if req.Timeout != nil && *req.Timeout < 60 {
		return bad("timeout %d is below the minimum of 60 seconds; omit it (or send null) for a "+
			"sandbox that never expires", *req.Timeout)
	}

	if len(req.Entrypoint) > 0 && strings.TrimSpace(req.Entrypoint[0]) == "" {
		return plan{}, http.StatusBadRequest, "SANDBOX::INVALID_ENTRYPOINT",
			"entrypoint[0] is empty; it must name the program to run"
	}

	if err := checkMetadata(req.Metadata); err != nil {
		return plan{}, http.StatusBadRequest, "SANDBOX::INVALID_METADATA_LABEL", err.Error()
	}

	for k := range req.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return bad("env key %q is not a valid variable name", k)
		}

		if k == tokenEnv {
			return bad("env %s is reserved: it carries execd's access token, which sbx mints", tokenEnv)
		}

		// A microVM's execd reads its control secret from here; one the caller set would win
		// over sbx's at boot and the re-key that wakes the sandbox would then fail.
		if k == execdctl.EnvControlSecret {
			return bad("env %s is reserved: it carries execd's control secret, which sbx mints", k)
		}
	}

	if p := req.Platform; p != nil {
		if p.OS != "linux" {
			return bad("platform.os %q: sbx runs linux containers only", p.OS)
		}

		if p.Arch != "amd64" && p.Arch != "arm64" {
			return bad("platform.arch %q must be amd64 or arm64", p.Arch)
		}
	}

	pl := plan{onIdle: spec.OnIdleFreeze, egressPolicy: policy, volumes: mounts, claims: claims,
		localImage: from.local, credentialProxy: credentialProxy}

	for k, v := range req.ResourceLimits {
		switch k {
		case "cpu":
			c, err := parseCPU(v)
			if err != nil {
				return bad("%v", err)
			}

			pl.cpu = strconv.FormatFloat(c, 'f', -1, 64)
		case "memory":
			m, err := parseMemory(v)
			if err != nil {
				return bad("%v", err)
			}

			pl.memory = strconv.FormatUint(m, 10)
		case "gpu":
			pl.gpus = strings.TrimSpace(v)
		default:
			// Refused rather than ignored: a limit that is silently dropped is a sandbox running
			// without the ceiling its caller believes it has.
			return bad("resourceLimits.%s is not a limit sbx can apply - cpu, memory and gpu are", k)
		}
	}

	extra, err := parsePorts(req.Extensions["sbx.ports"])
	if err != nil {
		return bad("%v", err)
	}

	switch req.Extensions["sbx.pool"] {
	case "", "off":
	default:
		return bad("extensions[\"sbx.pool\"] %q must be \"off\" (never serve this create from a warm "+
			"pool) or absent", req.Extensions["sbx.pool"])
	}

	switch req.Extensions["sbx.idle"] {
	case "", "freeze":
	case "sleep":
		pl.onIdle = ""
	case "never":
		// For a workload that works without any request reaching it: a poller, a queue worker,
		// an agent. Traffic is the only activity the daemon can see, so it would pause these.
		pl.idle, pl.onIdle = "never", ""
	default:
		return bad("extensions[\"sbx.idle\"] %q must be \"freeze\" (the default: memory kept), "+
			"\"sleep\" (stopped to 0 B; background processes do not survive) or \"never\" (never idled)", req.Extensions["sbx.idle"])
	}

	switch req.Extensions["sbx.hold"] {
	case "":
	case execdctl.HoldSignal:
		if s.runsAgent() {
			return bad("extensions[\"sbx.hold\"] is supported on docker and podman only")
		}

		pl.hold = true
	default:
		return bad("extensions[\"sbx.hold\"] %q must be %q or absent", req.Extensions["sbx.hold"], execdctl.HoldSignal)
	}

	if pl.labels, err = parseLabels(req.Extensions["sbx.labels"]); err != nil {
		return bad("extensions[\"sbx.labels\"]: %v", err)
	}

	if _, ok := s.p.(interface{ ContainerLabels() }); !ok && len(pl.labels) > 0 {
		return bad("extensions[\"sbx.labels\"] is supported on docker and podman only")
	}

	pl.iso, err = parseIsolation(req.Extensions["sbx.isolation"])
	if err != nil {
		return bad("%v", err)
	}

	if profile, ok := req.Extensions["sbx.hardening"]; ok {
		if profile != "agent-v1" || pl.iso != provider.IsolationGVisor || s.p.Name() != "docker" {
			return bad("sbx.hardening requires agent-v1 on docker with gvisor")
		}

		if len(req.Volumes) != 0 || pl.gpus != "" {
			return bad("agent-v1 does not accept volumes or GPUs")
		}

		pl.agentHardening = true
	}

	// Asked before anything is created, and only of a caller who asked for a tier: whether this
	// machine can run a sandbox at one is a property of the host, and finding out at `docker run`
	// would leave a sandbox the caller was told was coming. A create that names no tier is not
	// asking for anything, so there is nothing to refuse and nothing is probed - which is also
	// what keeps every create that exists today exactly as fast as it was.
	//
	// Refused, never downgraded. Running the container on the host kernel instead would answer
	// 202 and hand back a sandbox weaker than the one that was asked for, which is the whole
	// failure this is here to stop.
	if pl.iso != provider.IsolationContainer {
		if h, ok := s.p.(provider.IsolationHost); ok {
			if err := h.ProvidesIsolation(pl.iso); err != nil {
				return bad("extensions[\"sbx.isolation\"]: %v", err)
			}
		}
	}

	// A provider that cannot pause still gets a sandbox: idle then stops it. That is the one
	// place this degrades rather than refuses, because nothing was ASKED for - freeze is sbx's
	// default here, not the caller's request.
	if _, err := provider.PauserFor(s.p); err != nil {
		pl.onIdle = ""
	}

	now := s.now().UTC()

	pl.env = sandboxEnv

	// With a networkPolicy there is a filter they would configure; without one there is
	// nothing, and upstream drops them. Either way they never reach the workload.
	if policy != nil {
		pl.egressEnv = egressEnv
	}
	pl.rec = record{
		ID:               s.newID(),
		Image:            strings.TrimSpace(req.Image.URI),
		Entrypoint:       slices.Clone(req.Entrypoint),
		Metadata:         maps.Clone(req.Metadata),
		Extensions:       maps.Clone(req.Extensions),
		Platform:         req.Platform,
		Ports:            append([]int{execdPort}, extra...),
		Token:            newToken(),
		SnapshotID:       from.snapshotID,
		TemplateID:       from.templateID,
		CreatedAt:        now,
		CredentialProxy:  credentialProxy,
		State:            statePending,
		Reason:           "provisioning",
		Message:          "pulling the image and starting the sandbox",
		LastTransitionAt: now,
	}

	if req.Timeout != nil {
		exp := now.Add(time.Duration(*req.Timeout) * time.Second)
		pl.rec.ExpiresAt = &exp
	}

	return pl, 0, "", ""
}

// source is where a sandbox's image came from when it was not named directly.
type source struct {
	snapshotID, templateID string
	local                  bool
}

func present(raw json.RawMessage) bool {
	t := strings.TrimSpace(string(raw))
	return t != "" && t != "null" && t != "{}"
}

// provision does the slow part: pull, place execd, create, wait for /ping.
func (s *Server) provision(ctx context.Context, pl plan) {
	id := pl.rec.ID

	if len(pl.egressEnv) > 0 {
		keys := slices.Sorted(maps.Keys(pl.egressEnv))
		history.Append(history.Record{Kind: "event", Sandbox: id, Event: "egress.env", Actor: "osb",
			Message: "accepted for the egress filter, not applied by sbx's filter yet: " + strings.Join(keys, ", ")})
	}

	fail := func(reason, msg string) { s.failed(id, reason, msg, "") }

	insp, err := s.inspector()
	if err != nil {
		fail("unsupported", err.Error())
		return
	}

	// Pulled only when absent, as `docker run` and upstream's docker runtime both do. Pulling a
	// tag that is already here still asks the registry for its manifest - 2.8-3.2 s per create
	// on colima, measured, most of a cold create - and learns nothing unless the tag moved,
	// which is what an explicit `docker pull` on this machine is for.
	info, err := s.images.info(ctx, pl.rec.Image, insp.ImageInfo)
	if err != nil {
		if pu, ok := s.p.(provider.Puller); ok && !pl.localImage {
			// Never for a snapshot's image: it exists only on this engine, and a registry has
			// nothing to say about it but a misleading "not found".

			if err := pu.Pull(ctx, pl.rec.Image); err != nil {
				fail("image_pull_failed", fmt.Sprintf("pulling %s: %v - check the name and that this "+
					"machine can reach its registry (`docker pull %s`)", pl.rec.Image, err, pl.rec.Image))

				return
			}

			s.trace.mark(id, "image pulled")

			s.images.forget(pl.rec.Image)

			info, err = s.images.info(ctx, pl.rec.Image, insp.ImageInfo)
		}

		if err != nil {
			fail("image_inspect_failed", err.Error())
			return
		}
	}

	s.trace.mark(id, "image inspected")

	arch := normalizeArch(info.Arch)

	if p := pl.rec.Platform; p != nil && (info.OS != p.OS || arch != p.Arch) {
		fail("platform_mismatch", fmt.Sprintf("image %s is %s/%s, not the requested %s/%s - pull "+
			"the variant you want (`docker pull --platform %s/%s %s`) or drop platform",
			pl.rec.Image, info.OS, arch, p.OS, p.Arch, p.OS, p.Arch, pl.rec.Image))

		return
	}

	entry := pl.rec.Entrypoint
	if len(entry) == 0 {
		entry = append(slices.Clone(info.Entrypoint), info.Cmd...)
		if len(entry) == 0 {
			fail("invalid_entrypoint", fmt.Sprintf("no entrypoint was given and %s declares no "+
				"ENTRYPOINT or CMD - pass one, for example [\"tail\", \"-f\", \"/dev/null\"]", pl.rec.Image))

			return
		}

		s.update(id, func(r *record) { r.Entrypoint = entry })
	}

	env := maps.Clone(pl.env)
	if env == nil {
		env = map[string]string{}
	}

	env[tokenEnv] = pl.rec.Token

	// The authority its filter will sign with, mounted read-only and named in the environment, so
	// that the first process in there can trust a terminated tunnel. Delivered now because a trust
	// store is read once at startup: a certificate that arrived later would be one a long-running
	// agent never picks up.
	caPath, caEnv, err := s.credentialVaultCA(id, pl.credentialProxy, pl.egressPolicy)
	if err != nil {
		fail("credential_vault_unavailable", err.Error())

		return
	}

	files := map[string]string{}

	if caPath != "" {
		files[caPath] = vaultCAPath

		for k, v := range caEnv {
			// Never over a value the caller set. Someone who passed NODE_EXTRA_CA_CERTS meant
			// their own bundle, and replacing it would break whatever they added it for; the
			// mount and SBX_CREDENTIAL_VAULT_CA still tell them where this one is.
			if _, taken := env[k]; !taken {
				env[k] = v
			}
		}
	}

	delete(env, execdctl.EnvHold)

	if pl.hold {
		env[execdctl.EnvHold] = execdctl.HoldSignal
	}

	svc := spec.Service{
		Image: pl.rec.Image,
		Files: files,
		Ports: pl.rec.Ports,
		Env:   env,

		// Declared so the daemon's wake path can verify execd is serving rather than sleeping
		// two seconds and hoping - the fallback it takes for a service with no health check.
		// httpcheck is sbx's own, so it works in an image with no curl or wget; it does need
		// /bin/sh, because docker runs a health command through one.
		//
		// Every check is a runc exec, so the interval is paid per sandbox for as long as it
		// runs: every 5s was 20 execs a second at 100 sandboxes. The wake path runs this command
		// itself (Probe) rather than waiting on docker's verdict, and Running waits on execd's
		// own /ping, so docker's status only has to arrive once, promptly, after a start - which
		// the start interval gives - and can then be refreshed once a minute. See DECISIONS.md.
		Health:              execdMount + "/" + execdBinary + " httpcheck http://127.0.0.1:" + strconv.Itoa(execdPort) + "/ping",
		HealthInterval:      "60s",
		HealthStartInterval: "1s",
		CPU:                 pl.cpu,
		AgentHardening:      pl.agentHardening,
		Memory:              pl.memory,
		GPUs:                pl.gpus,
		OnIdle:              pl.onIdle,
		Idle:                pl.idle,
		Labels:              pl.labels,
		EgressPolicy:        pl.egressPolicy,
		VolumeMounts:        pl.volumes,
	}

	if s.runsAgent() {
		// The provider's PID 1 is execd already, with this as its child and env[tokenEnv] as its
		// token: nothing to seed, mount or wrap. No health command either - it runs the agent
		// from the /opt/sbx volume through /bin/sh, and the provider's readiness is execd
		// accepting on its own port (a VM's port is its own TCP stack, not a proxy's).
		svc.Entrypoint = entry
		svc.Health, svc.HealthInterval, svc.HealthStartInterval = "", "", ""
	} else {
		inj, err := provider.InjectorFor(s.p)
		if err != nil {
			fail("unsupported", err.Error())
			return
		}

		vol, err := s.placeExecd(ctx, inj, arch, pl.rec.Image)
		if err != nil {
			fail("execd_unavailable", err.Error())
			return
		}

		s.trace.mark(id, "execd placed")

		svc.Entrypoint = append([]string{execdMount + "/" + execdBinary, "execd",
			"--addr", ":" + strconv.Itoa(execdPort), "--"}, entry...)
		svc.ReadOnlyVolumes = map[string]string{vol: execdMount}
	}

	if err := svc.Validate(service); err != nil {
		fail("invalid_request", err.Error())
		return
	}

	// Asked before anything is created: whether this machine can run the filter is a property
	// of the host, and finding out at `docker run` would leave a half-made sandbox behind.
	if svc.Filtered() {
		if pf, ok := s.p.(provider.EgressPreflighter); ok {
			if err := pf.EgressPreflight(ctx, id); err != nil {
				fail("egress_unavailable", err.Error())
				return
			}
		}
	}

	if err := s.createContainer(ctx, id, svc, pl.iso); err != nil {
		if errors.Is(err, errGone) {
			return
		}

		if hp := (*hostPathChanged)(nil); errors.As(err, &hp) {
			fail("host_path_changed", err.Error())
			return
		}

		// Its own reason, not create_failed: nothing was attempted, and the fix is on this
		// machine (another create holding the lock), not in the request.
		if he := (*slotlock.HeldError)(nil); errors.As(err, &he) {
			fail("slot_lock_timeout", err.Error())
			return
		}

		fail("create_failed", err.Error())

		return
	}

	s.trace.mark(id, "container created")

	// Which form of egress filter the sandbox got is decided by the provider, in the create
	// above, so this is the first moment it can be asked - and the last moment before the
	// sandbox is reported Running. A credentialProxy that can never be honoured here is refused
	// by name now rather than left to surface as a 412 the first time somebody posts a vault
	// into a sandbox they were told was ready.
	if err := s.refuseWithoutAHostedFilter(ctx, pl); err != nil {
		fail("credential_proxy_unavailable", err.Error())
		return
	}

	// The server's context, not this create's: the daemon derives the new sandbox's listeners
	// from the context it is refreshed with, and this create's is cancelled the moment it
	// finishes - which closed the wake port just as the sandbox became Running.
	s.rt.Refresh(s.base)
	s.trace.mark(id, "daemon refreshed")

	s.waitReady(ctx, id)
}

// hostPathChanged is a host volume that no longer resolves to the directory that was allowed.
type hostPathChanged struct{ err error }

func (e *hostPathChanged) Error() string { return e.err.Error() }
func (e *hostPathChanged) Unwrap() error { return e.err }

// createContainer allocates the slot and creates the container under the machine's slot lock,
// then checks the sandbox was not deleted while that was happening.
//
// iso is the tier validate settled on, carried down rather than read from the request again: by
// here the create call has already answered 202 and nothing is refusable.
func (s *Server) createContainer(ctx context.Context, id string, svc spec.Service, iso provider.Isolation) error {
	// Labelled as the API's, so that a daemon which does not serve the API - the machine's own
	// unscoped one - never fronts, sleeps, reaps or wakes it (daemon/scope.go). Before the
	// slot-picker branch below, which returns early: every create path must carry it, pool
	// members included, or the fence has a hole exactly where the burst traffic goes.
	svc.OSBOwner = s.owner
	if svc.OSBOwner == "" {
		svc.OSBOwner = "sbx-serve"
	}

	if picker, ok := s.p.(provider.SlotPicker); ok {
		return s.createPicked(ctx, id, svc, picker, iso)
	}

	// Released as soon as the container exists (it then holds the slot for everyone to see),
	// and on every other path by the defer - once either way.
	var once sync.Once

	unlock, err := s.lockSlots(ctx)
	if err != nil {
		return slotLockErr(ctx, err)
	}

	release := func() { once.Do(unlock) }

	defer release()

	s.trace.mark(id, "slot lock held")

	slot, err := s.p.AllocSlot(ctx, id)
	if err != nil {
		return err
	}

	s.trace.mark(id, "slot allocated")

	eps := s.p.Endpoints(id, service, slot, 0, svc.Ports)

	if err := s.recheckHostMounts(svc); err != nil {
		return err
	}

	if err := s.p.Create(ctx, id, slot, 0, service, svc, eps, "", iso); err != nil {
		return err
	}

	release()

	// A DELETE that arrived while docker was creating found no container and removed only the
	// record. Without this the container would outlive the sandbox that owned it.
	if _, ok := s.snapshot(id); !ok || ctx.Err() != nil {
		_ = s.p.Remove(context.WithoutCancel(ctx), id)
		return errGone
	}

	return nil
}

// placeExecd makes sure the execd volume for this architecture exists and runs in this image.
func (s *Server) placeExecd(ctx context.Context, inj provider.Injector, arch, image string) (string, error) {
	src, err := s.execd(ctx, arch)
	if err != nil {
		return "", err
	}

	// One at a time: two creates seeding the same volume would each copy into it, and the
	// second copy can land while the first sandbox is exec'ing the file.
	s.seedMu.Lock()
	defer s.seedMu.Unlock()

	if s.seeded[src.Volume] {
		return src.Volume, nil
	}

	if !inj.VolumeRuns(ctx, src.Volume, execdBinary, image) {
		var err error

		if src.File != "" {
			err = inj.SeedFile(ctx, src.Volume, execdBinary, src.File, image)
		} else {
			err = inj.SeedFromImage(ctx, src.Volume, src.Image, "/usr/local/bin")
		}

		if err != nil {
			return "", fmt.Errorf("placing the sandbox agent in volume %s: %w", src.Volume, err)
		}

		if !inj.VolumeRuns(ctx, src.Volume, execdBinary, image) {
			return "", fmt.Errorf("the sandbox agent in volume %s does not run inside %s - it may "+
				"be built for another architecture; `docker volume rm %s` and set "+
				"SBX_EXECD_BINARY to a linux/%s build", src.Volume, image, src.Volume, arch)
		}
	}

	s.seeded[src.Volume] = true

	return src.Volume, nil
}

// waitReady moves a sandbox from Pending to Running once execd answers through the daemon's
// port - the address the caller will be handed - or to Failed, with the reason and the last
// lines the container printed.
func (s *Server) waitReady(ctx context.Context, id string) {
	began := s.now()
	deadline := began.Add(s.readyTimeout)

	var lastErr error

	// Backing off from 5 ms rather than a flat 250: execd is usually listening within a few ms
	// of `docker run` returning, and a flat interval rounded every create up to it when the
	// first ping lost that race. Capped, because each round is a container list and a ping.
	wait := 5 * time.Millisecond

	for {
		if ctx.Err() != nil {
			return
		}

		units, err := s.unitsOf(ctx, id)
		if err != nil {
			lastErr = err
		} else if len(units) == 0 {
			if _, ok := s.snapshot(id); ok {
				s.failed(id, "container_missing", "the container disappeared before it became "+
					"ready - removed outside the API (`docker rm`, `sbx rm`) or by the engine", "")
			}

			return
		} else {
			u := units[0]

			// Checked before pinging, and the ping only happens while it is running: a ping
			// through the wake port would START an exited container, and the crash would look
			// like a slow boot until the deadline.
			if !u.Running && !u.Paused {
				s.failed(id, "runtime_error", "the container stopped before execd answered ("+
					s.exitCause(ctx, u.Ref)+")", s.output(ctx, u.Ref))

				return
			}

			if len(u.Client) > 0 {
				lastErr = s.ping(ctx, u.Client[0].String())

				if lastErr == nil {
					s.trace.mark(id, "execd answered: Running")

					// One line per create, always: where the wait went.
					logs.Default.Info(id, service, "osb: Running %s after the create: execd answered",
						s.now().Sub(began).Round(time.Millisecond))

					eps := make([]string, 0, len(u.Client))
					for _, c := range u.Client {
						eps = append(eps, c.String())
					}

					warn := s.hostWarnings(ctx, id)

					s.update(id, func(r *record) {
						if r.State == statePending {
							r.transition(stateRunning, "", warn, s.now())
						}

						r.Endpoints = eps
					})

					if warn != "" {
						logs.Default.Warn(id, service, "osb: %s", warn)
						s.history(history.Record{Kind: "event", Sandbox: id, Event: "warning", Actor: "osb",
							Message: warn})
					}

					s.mu.Lock()
					delete(s.provisioning, id)
					s.mu.Unlock()

					return
				}

				s.trace.mark(id, "execd ping failed: "+lastErr.Error())
			}
		}

		if s.now().After(deadline) {
			ref := ""
			if len(units) > 0 {
				ref = units[0].Ref
			}

			last := "none - the container never had an address to ping"
			if lastErr != nil {
				last = lastErr.Error()
			}

			cause := fmt.Sprintf("execd did not answer /ping within %s (last error: %s)", s.readyTimeout, last)

			s.failed(id, "provision_timeout", cause, s.output(ctx, ref))

			return
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}

		wait = min(2*wait, 250*time.Millisecond)
	}
}

// failed moves a sandbox to Failed and says why in all three places anyone looks: the status
// message (cause, then the container's output), the daemon log and the history. The log and the
// history carry the cause only - never the container's output, which is the workload's to print
// and can hold anything it printed - and none of it ever carries the token or env.
//
// A Failed with no cause is the one failure nobody can act on, so an empty cause is replaced by a
// sentence saying it was empty rather than written as nothing.
func (s *Server) failed(id, reason, cause, output string) {
	cause = strings.TrimSpace(cause)
	if cause == "" {
		cause = "no cause was reported for " + reason + " - this is a bug in sbx; the daemon log " +
			"around this time has whatever else is known"
	}

	msg := cause
	if output != "" {
		msg += "\n" + output
	}

	if _, ok := s.update(id, func(r *record) { r.transition(stateFailed, reason, msg, s.now()) }); !ok {
		return
	}

	logs.Default.Error(id, service, "osb: Failed (%s): %s", reason, cause)
	s.history(history.Record{Kind: "event", Sandbox: id, Event: "failed", Actor: "osb",
		Message: reason + ": " + cause})
}

// exitCause is the runtime's account of why a container is not running - exit code, OOM kill,
// its own start error - where the provider can say. A workload killed by a signal prints nothing,
// so without this "it exited" is all a caller would ever learn.
func (s *Server) exitCause(ctx context.Context, ref string) string {
	er, ok := s.p.(provider.ExitReporter)
	if !ok {
		return "the " + s.p.Name() + " provider does not report exit states"
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	st, err := er.ExitOf(ctx, ref)
	if err != nil {
		return "its exit state could not be read: " + err.Error()
	}

	return st.String()
}

// output is the container's last lines, introduced, for the end of a failure message.
func (s *Server) output(ctx context.Context, ref string) string {
	if ref == "" {
		return "There is no container to read output from."
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	var b bytes.Buffer
	if err := s.p.Logs(ctx, ref, 20, false, &b); err != nil {
		return "Its output is unavailable: " + err.Error()
	}

	out := strings.TrimSpace(b.String())
	if out == "" {
		return "It printed nothing."
	}

	return "Its last output:\n" + out
}

// normalizeArch maps what an image reports to GOARCH spelling.
func normalizeArch(a string) string {
	switch a {
	case "aarch64", "arm64/v8":
		return "arm64"
	case "x86_64", "x86-64":
		return "amd64"
	}

	return a
}

// reap removes every sandbox whose expiry has passed.
func (s *Server) reap(ctx context.Context) {
	now := s.now()

	s.mu.Lock()

	var due []string

	for id, r := range s.recs {
		if r.ExpiresAt != nil && !now.Before(*r.ExpiresAt) && r.State != stateStopping {
			due = append(due, id)
		}
	}
	s.mu.Unlock()

	for _, id := range due {
		if err := s.remove(ctx, id, "expiry"); err != nil {
			logs.Default.Error(id, service, "osb: expired, but removing it failed: %v", err)
			continue
		}

		logs.Default.Info(id, service, "osb: expired and removed")
	}
}

// hostWarnings is what the provider says about the host being open to this sandbox (a microVM
// bridge whose guard is not in place), as one sentence for its Running status - or "".
func (s *Server) hostWarnings(ctx context.Context, id string) string {
	hw, ok := s.p.(provider.HostWarner)
	if !ok {
		return ""
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	return strings.Join(hw.HostWarnings(ctx, id), "; ")
}

// recheckHostMounts is the last thing before a create: the host paths were checked when the
// request arrived, and docker resolves them now, so a directory swapped for a symlink in between
// is refused rather than followed. The window left is the call to docker's own resolution.
//
// Both create paths call it. It used to sit only on the allocate-a-slot path, and the docker
// provider picks its own slot - so on the one provider that binds host paths, it never ran.
func (s *Server) recheckHostMounts(svc spec.Service) error {
	for _, m := range svc.VolumeMounts {
		if m.Host == "" {
			continue
		}

		if err := s.checkHostMount(m.Host); err != nil {
			return &hostPathChanged{err}
		}
	}

	return nil
}

// parseLabels reads "key=value,key=value".
func parseLabels(raw string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}

	out := map[string]string{}

	for _, pair := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(pair, "=")
		if _, dup := out[k]; !ok || dup {
			return nil, fmt.Errorf("%q is not a list of key=value with each key once", raw)
		}

		out[k] = v
	}

	return out, spec.ValidateLabels(out)
}
