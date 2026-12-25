package osb

// The warm pool: sandboxes created before anyone asks, so a create can be answered in
// milliseconds instead of the hundreds a container start costs.
//
// ComputeSDK's Burst TTI - create() to the first command, a hundred at once - is the benchmark
// this exists for, and every sandbox in it is new: wake-on-connect cannot help, and `docker run`
// alone is 150 ms on a quiet engine. What can is a container that already exists, execd already
// answering, frozen so it costs no CPU while it waits.
//
// A member is an ordinary API sandbox whose record carries its pool key and nothing a caller
// gave. That is what keeps it invisible - GET, list, delete and diagnostics all treat a pooled
// record as absent - while everything underneath (provisioning, the daemon fronting it, removal)
// is the same code a normal create runs. A claim then gives it a caller: the record takes the
// request's metadata and expiry, and - when the request carries env - execd is handed it through
// POST /sbx/claim and re-keyed in the same call. The id and the token were minted when the member
// was made and never left this process, so they are as new to the caller as a cold create's.
//
// On a microVM (a provider.PoolParker) a member is parked by its provider instead - asleep, a
// memory snapshot on disk holding no RAM, or paused with --osb-pool-freeze - and held in the
// daemon so no connection wakes it. Its claim is the provider's: restore or resume, then one
// re-key over vsock with the request's token, env and a fresh control secret.
//
// What a member cannot take on is anything that shapes the container: image, entrypoint, limits,
// ports, platform, idle mode, a network policy. A request that differs in any of them is not
// served from the pool; it takes the cold path, which is the same create it always was.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aryanmehrotra/sbx/internal/history"
	"github.com/aryanmehrotra/sbx/internal/logs"
	"github.com/aryanmehrotra/sbx/internal/provider"
)

// poolEntrypoint and poolLimits are what the OpenSandbox SDKs send when the caller leaves them
// out (DefaultEntrypoint and DefaultResourceLimits in sdks/sandbox/go/constants.go at
// release-1.1.0), so a pool built from them serves the SDKs' plain create(image).
var (
	poolEntrypoint = []string{"tail", "-f", "/dev/null"}
	poolLimits     = map[string]string{"cpu": "1", "memory": "2Gi"}
)

// PoolSpec is one --osb-pool entry: keep Size sandboxes of Image ready.
type PoolSpec struct {
	Image string
	Size  int
}

// defaultPoolSize is what IMAGE alone means.
const defaultPoolSize = 8

// ParsePool reads IMAGE[=N]. An image reference can contain ':' and '@' but never '=', so the
// last '=' is unambiguous.
func ParsePool(v string) (PoolSpec, error) {
	v = strings.TrimSpace(v)

	img, n, hasN := v, "", false
	if i := strings.LastIndex(v, "="); i >= 0 {
		img, n, hasN = v[:i], v[i+1:], true
	}

	img = strings.TrimSpace(img)
	if img == "" {
		return PoolSpec{}, fmt.Errorf("--osb-pool %q names no image - for example node:22-slim=10", v)
	}

	size := defaultPoolSize

	if hasN {
		var err error

		size, err = strconv.Atoi(strings.TrimSpace(n))
		if err != nil || size < 1 {
			return PoolSpec{}, fmt.Errorf("--osb-pool %q: the size after = must be a whole number of "+
				"sandboxes, at least 1 - for example %s=10", v, img)
		}
	}

	return PoolSpec{Image: img, Size: size}, nil
}

// pool is the ready members of one key and the bookkeeping to keep it full.
type pool struct {
	spec     PoolSpec
	key      string
	template createRequest

	mu      sync.Mutex
	ready   []poolMember
	filling int

	// lastTake is when a member was last claimed. Refill waits for claims to go quiet - see
	// fill.
	lastTake time.Time

	// failures counts members that did not make it in a row; it spaces the retries, so an image
	// that cannot be pulled is not a create loop running flat out for the life of the daemon.
	failures int

	wake chan struct{}
}

// poolMember is a frozen sandbox ready to be claimed.
type poolMember struct {
	id     string
	token  string // the token it was started with; only this process ever held it
	addr   string // execd through the daemon's wake port
	frozen bool

	// ref is the provider's handle for the member, and parked says the provider parked it
	// (PoolParker): its claim is the provider's wake and re-key, not POST /sbx/claim.
	ref    string
	parked bool
}

func (p *pool) poke() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// take removes one ready member, or reports there is none.
func (p *pool) take() (poolMember, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if len(p.ready) == 0 {
		return poolMember{}, false
	}

	m := p.ready[0]
	p.ready = p.ready[1:]
	p.lastTake = time.Now()

	return m, true
}

// poolKey is everything that shapes the container of a validated plan. Two plans with the same
// key get containers no caller could tell apart, so a member made for one can serve the other.
// Empty means the plan cannot be served from any pool.
func poolKey(pl plan) string {
	if pl.egressPolicy != nil || pl.hold {
		return ""
	}

	plat := ""
	if p := pl.rec.Platform; p != nil {
		plat = p.OS + "/" + p.Arch
	}

	ports := make([]string, 0, len(pl.rec.Ports))
	for _, p := range pl.rec.Ports {
		ports = append(ports, strconv.Itoa(p))
	}

	return strings.Join([]string{
		pl.rec.Image,
		strings.Join(pl.rec.Entrypoint, "\x00"),
		pl.cpu, pl.memory, pl.gpus, pl.onIdle + pl.idle,
		strings.Join(ports, ","),
		plat,
		fmt.Sprint(pl.labels), // fmt prints a map in key order
	}, "\x01")
}

// newPools builds one pool per spec. A spec that does not validate is a startup error: a pool
// that can never fill is a misconfiguration to say at once, not a log line every few seconds.
func (s *Server) newPools(specs []PoolSpec) error {
	// A member on a provider that runs the agent itself is a VM parked asleep (or frozen) and
	// re-keyed by that provider per claim - never a running VM claimed through the container
	// path's POST /sbx/claim. A RunsAgent provider that cannot park one (the helper-VM path on a
	// Mac or Windows) is refused by name, rather than served by the wrong mechanism.
	if _, ok := s.p.(provider.PoolParker); len(specs) > 0 && s.runsAgent() && !ok {
		return fmt.Errorf("--osb-pool on the %s provider: this host's microVMs cannot be parked and "+
			"re-keyed per claim (a warm pool needs Firecracker run directly, on Linux with /dev/kvm) - "+
			"start without --osb-pool; every create is a cold boot", s.p.Name())
	}

	for _, sp := range specs {
		tpl := createRequest{
			Image:          &imageSpec{URI: sp.Image},
			Entrypoint:     slices.Clone(poolEntrypoint),
			ResourceLimits: poolLimits,
		}

		pl, status, _, msg := s.validate(tpl)
		if status != 0 {
			return fmt.Errorf("--osb-pool %s: %s", sp.Image, msg)
		}

		key := poolKey(pl)

		if old, ok := s.pools[key]; ok {
			old.spec.Size += sp.Size
			continue
		}

		s.pools[key] = &pool{spec: sp, key: key, template: tpl, wake: make(chan struct{}, 1)}
	}

	return nil
}

// fromPool answers a create from a warm member when the plan matches a pool. It reports false,
// having written nothing, when there is no pool for the plan or no member ready - the caller
// then takes the cold path.
func (s *Server) fromPool(w http.ResponseWriter, r *http.Request, raw []byte, req createRequest, pl plan) bool {
	if len(s.pools) == 0 {
		return false
	}

	if why := poolBlocker(raw, req); why != "" {
		if req.Extensions["sbx.pool"] != "off" { // asked for, so not worth a line
			s.notePoolMiss(pl.rec.ID, why)
		}

		return false
	}

	key := poolKey(pl)

	p := s.pools[key]
	if p == nil {
		if key != "" {
			s.notePoolMiss(pl.rec.ID, s.poolDiff(key))
		}

		return false
	}

	// Refilled whatever happens next: a member taken is a member to replace, and one that
	// turns out to be broken is too.
	defer p.poke()

	for {
		m, ok := p.take()
		if !ok {
			return false
		}

		rec, err := s.claim(r.Context(), m, pl)
		if err != nil {
			logs.Default.Warn(m.id, service, "osb: pool member could not be claimed, discarding it: %v", err)
			s.discard(m.id)

			continue
		}

		resp := render(rec, nil, false)
		at := rec.LastTransitionAt
		resp.Status = statusJSON{State: stateRunning, LastTransitionAt: &at}

		s.trace.mark(rec.ID, "create answered Running (warm pool)")

		w.Header().Set("Location", "/v1/sandboxes/"+rec.ID)
		writeJSON(w, http.StatusAccepted, resp)

		return true
	}
}

// claim hands a member to the caller of pl: thawed, execd re-keyed with pl's token and given
// pl's env, and the record rewritten as the caller's sandbox.
func (s *Server) claim(ctx context.Context, m poolMember, pl plan) (record, error) {
	s.trace.begin(m.id)

	if m.parked {
		if err := s.claimParked(ctx, m, pl); err != nil {
			return record{}, err
		}

		return s.recordClaim(m, pl)
	}

	if m.frozen {
		if err := s.rt.Thaw(ctx, m.id); err != nil {
			return record{}, fmt.Errorf("thawing: %w", err)
		}

		s.trace.mark(m.id, "thawed")
	}

	// Re-keyed on every claim, env or not. The member's token existed before its caller did,
	// and anything minted ahead of a caller is a secret that could be shared - by a snapshot a
	// member was cloned from, by a log of the pool's own traffic. A token minted for this
	// request is not. The round trip is the price: see docs/BENCHMARKS.md.
	if err := s.claimExecd(ctx, m.addr, m.token, pl.rec.Token, pl.env); err != nil {
		return record{}, fmt.Errorf("re-keying execd: %w", err)
	}

	s.trace.mark(m.id, "execd re-keyed")

	return s.recordClaim(m, pl)
}

// claimParked wakes a member the provider parked and has the provider re-key its execd with pl's
// token and env - one call, under the VM's lock, so nothing reaches the member between its wake
// and its new identity. Only then is the daemon's hold released and the caller's traffic let in.
func (s *Server) claimParked(ctx context.Context, m poolMember, pl plan) error {
	pp, ok := s.p.(provider.PoolParker)
	if !ok {
		return errors.New("the provider cannot claim a parked member")
	}

	if err := pp.Claim(ctx, m.ref, pl.rec.Token, pl.env); err != nil {
		return fmt.Errorf("waking and re-keying the microVM: %w", err)
	}

	s.trace.mark(m.id, "woken and re-keyed")
	s.rt.Hold(m.id, false)

	return nil
}

// recordClaim rewrites a re-keyed member's record as the caller's sandbox and hands it to the
// caller's idle policy.
func (s *Server) recordClaim(m poolMember, pl plan) (record, error) {
	token := pl.rec.Token

	now := s.now().UTC()

	s.mu.Lock()

	r, ok := s.recs[m.id]
	if !ok || r.Pool == "" {
		s.mu.Unlock()
		return record{}, errors.New("the member's record is gone")
	}

	r.Pool = ""
	r.Metadata = pl.rec.Metadata
	r.Extensions = pl.rec.Extensions
	r.Token = token
	r.CreatedAt = now
	r.ExpiresAt = pl.rec.ExpiresAt
	r.transition(stateRunning, "", "", now)
	s.mu.Unlock()

	if err := s.persist(m.id); err != nil {
		// Not claimed, then: a sandbox whose expiry and token live only in memory would come
		// back after a restart as a pool member, and be removed with the caller's work in it.
		// Hidden again at once; the caller discards it.
		s.mu.Lock()
		if r, ok := s.recs[m.id]; ok {
			r.Pool = "claim-failed"
		}
		s.mu.Unlock()

		return record{}, fmt.Errorf("recording the claim under %s: %w", s.store.dir, err)
	}

	// The caller's now, so the caller's idle policy - with its clock starting here.
	s.rt.Pin(m.id, false)

	s.history(history.Record{Kind: "event", Sandbox: m.id, Event: "created", Actor: "osb",
		Message: "image " + pl.rec.Image + " (from the warm pool)"})

	rec, _ := s.snapshot(m.id)

	return rec, nil
}

// claimExecdHTTP is the real Options.Claim: execd's POST /sbx/claim, through the wake port.
func claimExecdHTTP(ctx context.Context, addr, oldToken, newToken string, env map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	body, _ := json.Marshal(map[string]any{"accessToken": newToken, "envs": env})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/sbx/claim", bytes.NewReader(body))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(tokenHeader, oldToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		var e errorBody
		_ = json.NewDecoder(resp.Body).Decode(&e)

		return fmt.Errorf("execd answered %s: %s %s - is the execd volume from an sbx older than "+
			"the warm pool? `docker volume rm` it and restart sbx serve", resp.Status, e.Code, e.Message)
	}

	return nil
}

// discard removes a member that cannot be used, off the request path.
func (s *Server) discard(id string) {
	s.wg.Add(1)

	go func() {
		defer s.wg.Done()

		ctx, cancel := context.WithTimeout(context.WithoutCancel(s.base), time.Minute)
		defer cancel()

		if err := s.remove(ctx, id, "pool"); err != nil {
			logs.Default.Warn(id, service, "osb: could not remove a pool member: %v", err)
		}
	}()
}

// fill keeps one pool at its size until ctx is done. Members are made concurrently, but no more
// than poolConcurrency at once across every pool: a refill is background work, and a hundred
// `docker run`s fired together would slow down the very creates it is refilling for.
func (s *Server) fill(ctx context.Context, p *pool) {
	for {
		s.awaitQuiet(ctx, p)

		p.mu.Lock()
		need := p.spec.Size - len(p.ready) - p.filling
		backoff := time.Duration(0)

		if p.failures > 0 {
			backoff = min(time.Duration(p.failures)*2*time.Second, time.Minute)
		}
		p.mu.Unlock()

		if backoff > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
		}

		for range max(need, 0) {
			select {
			case <-ctx.Done():
				return
			case s.poolSem <- struct{}{}:
			}

			p.mu.Lock()
			p.filling++
			p.mu.Unlock()

			s.wg.Add(1)

			go func() {
				defer s.wg.Done()
				defer func() { <-s.poolSem }()

				ok := s.addMember(ctx, p)

				p.mu.Lock()
				p.filling--

				if ok {
					p.failures = 0
				} else {
					p.failures++
				}
				p.mu.Unlock()

				p.poke()
			}()
		}

		select {
		case <-ctx.Done():
			return
		case <-p.wake:
		}
	}
}

// addMember makes one member: an ordinary create with the pool's template, then frozen. It
// reports whether the member joined the pool.
func (s *Server) addMember(ctx context.Context, p *pool) bool {
	pl, status, _, msg := s.validate(p.template)
	if status != 0 {
		logs.Default.Error("", "", "osb: pool %s: %s", p.spec.Image, msg)
		return false
	}

	pl.rec.Pool = p.key
	pl.rec.Reason, pl.rec.Message = "pool", "a warm-pool member; invisible until claimed"

	id := pl.rec.ID

	s.mu.Lock()
	s.recs[id] = &pl.rec
	s.mu.Unlock()

	if err := s.persist(id); err != nil {
		s.mu.Lock()
		delete(s.recs, id)
		s.mu.Unlock()
		logs.Default.Error(id, service, "osb: pool %s: could not record a member under %s: %v",
			p.spec.Image, s.store.dir, err)

		return false
	}

	mctx, cancel := context.WithCancel(ctx)

	s.mu.Lock()
	s.provisioning[id] = cancel
	s.mu.Unlock()

	// Pinned before it exists, so the reaper never idles it between being made and claimed.
	s.rt.Pin(id, true)

	defer cancel()

	s.provision(mctx, pl)

	rec, ok := s.snapshot(id)
	if !ok || ctx.Err() != nil {
		return false
	}

	if rec.State != stateRunning {
		logs.Default.Warn(id, service, "osb: pool %s: a member failed to start (%s: %s)",
			p.spec.Image, rec.Reason, rec.Message)
		s.discard(id)

		return false
	}

	units, err := s.unitsOf(ctx, id)
	if err != nil || len(units) == 0 {
		s.discard(id)
		return false
	}

	if pp, ok := s.p.(provider.PoolParker); ok && s.runsAgent() {
		return s.parkMember(ctx, p, pp, id, rec.Token, units[0].Ref)
	}

	if len(units[0].Client) == 0 {
		s.discard(id)
		return false
	}

	// Frozen and held when asked for: a member then costs no CPU while it waits, and nothing
	// that connects to its port can thaw it. Otherwise it stays pinned running (from before it
	// was made, below), and a claim touches no container at all.
	if s.poolFreeze {
		if err := s.rt.Freeze(ctx, id); err != nil {
			logs.Default.Warn(id, service, "osb: pool %s: could not freeze a member: %v", p.spec.Image, err)
			s.discard(id)

			return false
		}
	}

	p.mu.Lock()
	p.ready = append(p.ready, poolMember{id: id, token: rec.Token, addr: units[0].Client[0].String(), frozen: s.poolFreeze})
	p.mu.Unlock()

	return true
}

// parkMember parks a new microVM member through its provider: asleep, a snapshot on disk holding
// no RAM, or frozen in RAM with --osb-pool-freeze. Held in the daemon first, so no connection can
// wake it while it waits - a wake would restore it with the member's own token - and left pinned,
// so the reaper never idles it either.
func (s *Server) parkMember(ctx context.Context, p *pool, pp provider.PoolParker, id, token, ref string) bool {
	s.rt.Hold(id, true)

	if err := pp.Park(ctx, ref, s.poolFreeze); err != nil {
		logs.Default.Warn(id, service, "osb: pool %s: could not park a member: %v", p.spec.Image, err)
		s.discard(id)

		return false
	}

	p.mu.Lock()
	p.ready = append(p.ready, poolMember{id: id, token: token, ref: ref, parked: true, frozen: s.poolFreeze})
	p.mu.Unlock()

	return true
}

// drainPools removes every member that was never claimed. Called on the way out: a member is
// only useful to the process that holds its token, and left behind it is a frozen container
// nobody will ever claim.
func (s *Server) drainPools(ctx context.Context) {
	s.mu.Lock()

	var ids []string

	for id, r := range s.recs {
		if r.Pool != "" {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()

	if len(ids) == 0 {
		return
	}

	var wg sync.WaitGroup

	sem := make(chan struct{}, 8)

	for _, id := range ids {
		wg.Add(1)

		sem <- struct{}{}

		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			if err := s.remove(ctx, id, "pool"); err != nil {
				logs.Default.Warn(id, service, "osb: could not remove a pool member on the way out: %v - "+
					"`sbx rm %s` removes it", err, id)
			}
		}()
	}

	wg.Wait()
}

type poolStatus struct {
	Image   string `json:"image"`
	Size    int    `json:"size"`
	Ready   int    `json:"ready"`
	Filling int    `json:"filling"`
}

// poolStatus serves GET /sbx/v1/pool: how full each pool is. An sbx extension, outside /v1, for
// operators and for the benchmark, which waits for a full pool before it measures.
func (s *Server) poolStatus(w http.ResponseWriter, _ *http.Request) {
	out := []poolStatus{}

	for _, p := range s.pools {
		p.mu.Lock()
		out = append(out, poolStatus{Image: p.spec.Image, Size: p.spec.Size, Ready: len(p.ready), Filling: p.filling})
		p.mu.Unlock()
	}

	slices.SortFunc(out, func(a, b poolStatus) int { return strings.Compare(a.Image, b.Image) })

	writeJSON(w, http.StatusOK, out)
}

// refillQuiet is how long claims must pause before a refill starts.
const refillQuiet = 300 * time.Millisecond

// awaitQuiet holds a refill back while claims are arriving, unless the pool is down to its last
// quarter. A burst of claims is exactly when a refill hurts most: every `docker run` it fires
// competes with the thaws the burst is waiting on, in the same dockerd. Measured at 20 at once,
// refill running alongside moved the median claim from ~30 ms to ~190 ms. The floor is there so
// that sustained load, which never goes quiet, still gets members made.
func (s *Server) awaitQuiet(ctx context.Context, p *pool) {
	for {
		p.mu.Lock()
		wait := refillQuiet - time.Since(p.lastTake)
		low := len(p.ready)*4 <= p.spec.Size
		p.mu.Unlock()

		if wait <= 0 || low {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// poolFields are the request fields a member can honour: the ones that shape the container are
// matched by poolKey, and the rest (env, metadata, timeout) are applied at the claim. Anything
// else - volumes, a snapshot or template, a network policy, or a field this sbx does not know,
// such as one upstream adds later - sends the create down the cold path. A whitelist, because
// the failure of a blacklist is silent: a member made without the mount answers Running and the
// caller's storage is simply not there.
var poolFields = map[string]bool{
	"image": true, "entrypoint": true, "resourceLimits": true, "timeout": true,
	"env": true, "metadata": true, "extensions": true, "platform": true,
}

// poolExtensions are the extensions a claim can carry: none change the container.
var poolExtensions = map[string]bool{"sbx.pool": true}

func poolable(raw []byte, req createRequest) bool { return poolBlocker(raw, req) == "" }

// poolBlocker is why a request can never be served from a pool, or "" when it can be.
func poolBlocker(raw []byte, req createRequest) string {
	if req.Extensions["sbx.pool"] == "off" {
		return `extensions["sbx.pool"] is "off"`
	}

	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return "the body is not a JSON object"
	}

	for _, k := range slices.Sorted(maps.Keys(fields)) {
		v := fields[k]
		if !poolFields[k] && present(v) && string(v) != "[]" && string(v) != `""` && string(v) != "false" {
			return fmt.Sprintf("for this create: it sets %q, which a pool member cannot carry", k)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(req.Extensions)) {
		if !poolExtensions[k] {
			return fmt.Sprintf("for this create: it sets extensions[%q], which a pool member cannot carry", k)
		}
	}

	return ""
}

// poolKeyFields names poolKey's parts, in its order, as a caller would spell them.
var poolKeyFields = []string{"image", "entrypoint", "resourceLimits.cpu", "resourceLimits.memory",
	"resourceLimits.gpu", `extensions["sbx.idle"]`, `extensions["sbx.ports"]`, "platform",
	`extensions["sbx.labels"]`}

// poolDiff says which fields of a plan's key differ from the nearest pool's: the pool with the
// fewest differences, the same image first. A create that omits resourceLimits while the pool
// was built with the SDKs' defaults is the case this exists for - it looks like a pool hit and
// quietly takes the cold path.
func (s *Server) poolDiff(key string) string {
	got := strings.Split(key, "\x01")

	best, bestN := "", -1

	for _, pk := range slices.Sorted(maps.Keys(s.pools)) {
		want := strings.Split(pk, "\x01")
		if len(want) != len(got) || len(got) != len(poolKeyFields) {
			continue
		}

		var diffs []string

		for i := range got {
			switch {
			case got[i] == want[i]:
			case poolKeyFields[i] == "entrypoint":
				// The caller's argv: it can carry a secret, and is not ours to write to a log.
				diffs = append(diffs, "entrypoint differs from the pool's")
			default:
				diffs = append(diffs, fmt.Sprintf("%s is %s, the pool's is %s", poolKeyFields[i],
					keyPart(got[i]), keyPart(want[i])))
			}
		}

		n := len(diffs)
		if got[0] != want[0] {
			n += len(poolKeyFields) // another image is never the nearest pool
		}

		if bestN < 0 || n < bestN {
			best, bestN = "for image "+strconv.Quote(got[0])+": "+strings.Join(diffs, "; "), n
		}
	}

	if best == "" {
		best = "for image " + strconv.Quote(got[0]) + ": no pool has this shape"
	}

	return best
}

// keyPart is one of a key's values as a log line may show it: quoted, so a value can never break
// the line. Never the entrypoint, which poolDiff names without its value.
func keyPart(v string) string {
	if v == "" {
		return "unset"
	}

	return strconv.Quote(v)
}

// poolMissEvery is how often one distinct pool miss is logged. A client that always misses the
// same way sends the same create all day; one line per window says so without a line per create.
const poolMissEvery = 10 * time.Minute

// notePoolMiss logs why a create was not served from a pool, once per distinct reason per
// poolMissEvery. Reasons carry request values (an image, a limit), so the set is bounded: past
// poolMissKeep entries the stale ones go, and at most half of it survives.
func (s *Server) notePoolMiss(id, why string) {
	const poolMissKeep = 256

	now := s.now()

	s.poolMissMu.Lock()

	if last, ok := s.poolMisses[why]; ok && now.Sub(last) < poolMissEvery {
		s.poolMissMu.Unlock()
		return
	}

	if s.poolMisses == nil || len(s.poolMisses) >= poolMissKeep {
		kept := map[string]time.Time{}

		for k, t := range s.poolMisses {
			if now.Sub(t) < poolMissEvery && len(kept) < poolMissKeep/2 {
				kept[k] = t
			}
		}

		s.poolMisses = kept
	}

	s.poolMisses[why] = now
	s.poolMissMu.Unlock()

	logs.Default.Info(id, service, "osb: pool miss %s - it takes the cold path. Pool members are "+
		"keyed on image, entrypoint, resourceLimits, ports, platform and idle mode; the SDKs send "+
		"entrypoint [tail -f /dev/null] and resourceLimits cpu 1, memory 2Gi when those are left "+
		"out, which is what --osb-pool builds", why)
}
