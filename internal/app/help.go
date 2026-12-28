package app

// Per-command help.
//
// `sbx create --help` used to print Go's default flag dump: a list of flags, no synopsis, no
// mention that the command takes a sandbox name at all, and no example. Somebody who has to
// read that has already been told by the top-level help that this command exists - what they
// came for is how to type it, which was the one thing missing.
//
// So every flag set gets a synopsis and one real example. The example matters more than the
// prose: people copy it, change one word, and get on with their day.

import (
	"flag"
	"fmt"
	"os"
	"strings"
)

// help is what each command is for, in the reader's terms rather than the implementation's.
var help = map[string]struct{ synopsis, about, example string }{
	"create": {
		"sbx create <sandbox> [--spec sandbox.json | --template NAME] [--optional]",
		"Make a sandbox from a spec, or from a built-in template if you have no spec yet.\n" +
			"Its services start asleep; the first connection wakes them.",
		"sbx create feature-x --template postgres",
	},
	"env": {
		"sbx env <sandbox> [--shell posix|fish|powershell|cmd|json]",
		"Print the addresses of a sandbox's services, ready to eval into your shell: each\n" +
			"export, and <SERVICE>_HOST/_PORT for a service no export names (one from sbx add).\n" +
			"--shell json is for anything that parses rather than sources.",
		`eval "$(sbx env feature-x)"`,
	},
	"fc": {
		"sbx fc backend | sbx fc vm status|start|stop|rm [--cpus N] [--memory GiB] [--disk GiB]",
		"Firecracker microVMs on a host without /dev/kvm. `backend` says what a microVM would\n" +
			"run on here and why: directly on Linux with KVM, in a helper VM on an Apple M3+ Mac\n" +
			"with macOS 15+ (lima, else colima) or on Windows 11 (WSL2), or refused with the fix.\n" +
			"`vm` manages that helper VM; `sbx serve --provider firecracker` and every sandbox\n" +
			"command with --provider firecracker start it on demand, so you rarely need to.",
		"sbx fc backend && sbx serve --provider firecracker",
	},
	"ready": {
		"sbx ready <sandbox> [--timeout 90s]",
		"Block until every service really answers, then exit 0. For CI, where the next step\n" +
			"starts the moment this returns and a port that is merely open is not enough.",
		"sbx create ci-$GITHUB_RUN_ID --template postgres && sbx ready ci-$GITHUB_RUN_ID",
	},
	"wake": {
		"sbx wake <sandbox> [--timeout 90s]",
		"Wake a sandbox now and wait until it is serving - the same wake a connection triggers,\n" +
			"asked for explicitly. The pair to sleep, for an orchestrator that parks and resumes\n" +
			"sandboxes rather than waiting on the idle timer.",
		"sbx wake agent-42",
	},
	"sleep": {
		"sbx sleep <sandbox>",
		"Park a sandbox now: stop every running service and drop it to 0 B, without waiting out\n" +
			"the idle timer. The daemon still wakes it on the next connection - this only overrides\n" +
			"the idle policy for one transition.",
		"sbx sleep agent-42",
	},
	"mcp": {
		"sbx mcp [--url http://127.0.0.1:8080] [--key KEY]",
		"A Model Context Protocol server on stdin/stdout, for Claude Code, Cursor and any other\n" +
			"MCP client. It offers the same tools as OpenSandbox's MCP server - sandbox_create,\n" +
			"command_run, file_read, file_write and the rest - and speaks OpenSandbox's HTTP API,\n" +
			"so it drives `sbx serve --osb-addr` or a real OpenSandbox server alike.\n" +
			"--url defaults to $SBX_OSB_URL, then $OPEN_SANDBOX_DOMAIN; --key to $SBX_OSB_KEY,\n" +
			"then $OPEN_SANDBOX_API_KEY - upstream's names, so an existing config carries over -\n" +
			"then, for a loopback --url only, the key sbx serve generated in ~/.sbx/osb/key.",
		"claude mcp add sbx -- sbx mcp",
	},
	"with": {
		"sbx with <sandbox> [--template T | --spec F] [--keep] [--timeout 90s] -- <command>",
		"Run a command against an ephemeral sandbox: create it, wait until it serves, run the\n" +
			"command with the sandbox's env exported, and ALWAYS remove it afterwards - on success,\n" +
			"on a failing test, or on an interrupt. The Testcontainers shape: the fixture lives\n" +
			"exactly as long as the command and cleans up even when the command is killed, which a\n" +
			"create/env/rm script does not guarantee. The command's own exit status is sbx's.\n" +
			"SIGINT and SIGTERM are passed on to the command, then the sandbox is removed and sbx\n" +
			"exits 130 or 143. It refuses a sandbox name already in use, or one another sbx is\n" +
			"creating, since it removes the sandbox afterwards - and it removes only what it made.\n" +
			"A create that fails is removed too. `--timeout` bounds each wait for a service.\n" +
			"`--keep` leaves the sandbox for inspection and says how to remove it.",
		"sbx with test-db --template postgres -- go test ./...",
	},
	"add": {
		"sbx add <sandbox> <service> --image IMG --port N[,...] [--health CMD] [--env K=V,...]",
		"Put a service into a sandbox that its spec never declared. For an agent mid-task\n" +
			"that turns out to need a cache, without editing a file first.",
		"sbx add feature-x cache --image redis:7-alpine --port 6379 --health 'redis-cli ping'",
	},
	"egress": {
		"sbx egress <sandbox> [service] [--allow H]... [--deny H]... [--remove H]... [--default allow|deny] [--reset] [--show] [--json]",
		"Read or change a running sandbox's network policy, without recreating it. Rules are\n" +
			"OpenSandbox's: hosts, *.wildcards, IPs and CIDRs, first matching name wins, an\n" +
			"address deny beats an address allow. New rules go ahead of the existing ones.\n" +
			"Only a sandbox created with egress_policy, egress_allow or egress: \"allow\" has a\n" +
			"filter to change; --reset goes back to what its spec declared.",
		"sbx egress agent-1 --deny '*.pastebin.com' --deny 10.0.0.0/8 --default allow",
	},
	"snapshot": {
		"sbx snapshot [--replace] <sandbox> <name> | sbx snapshot --rm <name>",
		"Save every service's filesystem under a name. Data only: processes start cold when\n" +
			"a fork of it is woken. Running services are paused for the copy and thawed after, so\n" +
			"a database is saved at one instant. A failed snapshot removes what it wrote. A name\n" +
			"that is taken is refused; --replace removes that snapshot whole, then takes a fresh\n" +
			"one. --rm deletes one snapshot's images and volumes; both refuse while a fork still\n" +
			"runs from it.",
		"sbx snapshot main golden",
	},
	"fork": {
		"sbx fork <snapshot> <new-sandbox>",
		"Make a sandbox from a snapshot. Seed and migrate once, then hand every agent its own\n" +
			"copy; a write in one is invisible to the others.",
		"sbx fork golden agent-1",
	},
	"checkpoint": {
		"sbx checkpoint <sandbox> <name>",
		"Save every running service's MEMORY and processes, and freeze it - so a resume brings\n" +
			"back a half-finished REPL, a warmed cache or a connection mid-handshake, not a cold\n" +
			"start against a warm disk. Needs CRIU on a Linux host. Verified on a **podman**\n" +
			"runtime, whose CRIU restore is reliable; docker's own checkpoint restore is\n" +
			"unmaintained and fails even where podman succeeds, so sbx routes through podman when\n" +
			"it is the runtime. Refused against a local engine on macOS (a VM); a Linux daemon\n" +
			"reached over tcp:// is checked like any other. Filesystem-only is sbx snapshot.",
		"sbx checkpoint agent-42 mid-thought",
	},
	"resume": {
		"sbx resume <sandbox> <name>",
		"Restore a sandbox from a checkpoint, resuming its memory and processes where they were\n" +
			"frozen. The pair to checkpoint. A service running now was woken after the checkpoint,\n" +
			"so resume refuses it: sbx sleep the sandbox first to go back to the checkpoint.",
		"sbx resume agent-42 mid-thought",
	},
	"gc": {
		"sbx gc [--older-than DURATION] [--snapshots] [--force]",
		"Reclaim volumes and images that dead sandboxes left behind, and the egress filter and\n" +
			"bridge a half-finished create left. Lists what it would remove and does nothing else\n" +
			"unless you pass --force. A snapshot a sandbox still runs from is never offered, with\n" +
			"or without --force, and a filter is left alone for fifteen minutes so a create still\n" +
			"building its image keeps it. Lock files left by a killed create (~/.sbx/locks) are\n" +
			"listed and removed the same way.",
		"sbx gc --older-than 168h --force",
	},
	"doctor": {
		"sbx doctor [--json]",
		"What this machine can and cannot do: docker or kubernetes, whether a daemon is\n" +
			"running, which isolation runtimes exist, and whether `sbx serve` holds a sandbox's\n" +
			"egress filter itself or runs it as a container. Run it first when something is wrong.",
		"sbx doctor",
	},
	"install": {
		"sbx install [NAME...] [--yes] [--dry-run]",
		"Install what `sbx doctor` reports missing. With no names, everything missing that can be\n" +
			"installed here. Tools come from this machine's package manager (apt-get, dnf, pacman,\n" +
			"apk or brew): docker, kubectl, cloudflared, redis-cli, mkfs.ext4, iptables. The runtimes\n" +
			"are registered with this machine's dockerd in /etc/docker/daemon.json: gvisor (a pinned,\n" +
			"sha512-checked release), kata (the distribution's package, needs /dev/kvm) and\n" +
			"checkpoint (CRIU, and experimental on - this one restarts dockerd). It prints every\n" +
			"command first and asks before running any; --dry-run stops there, --yes skips the question.",
		"sbx install gvisor --dry-run",
	},
	"prewarm": {
		"sbx prewarm [--provider firecracker] [--spec sandbox.json | IMAGE...]",
		"Pull the images now, so the first create is not a download. On firecracker it also\n" +
			"builds each image's root filesystem, which for a large image is most of a first create.\n" +
			"On docker it also pulls the helpers the spec would run: alpine:3, which snapshot and\n" +
			"fork copy volumes with, if a service declares a volume; the egress filter's builder\n" +
			"and runtime images if a service is filtered. Named images get no helpers.\n" +
			"Useful in a CI image or before a demo.",
		"sbx prewarm --provider firecracker python:3.11-slim",
	},
	"init": {
		"sbx init [--template NAME] [--yes]",
		"At a terminal: asks what this branch needs and writes sandbox.json.\n" +
			"Piped, it prints a spec to stdout instead, so `sbx init > sandbox.json` still works.",
		"sbx init",
	},
	"validate": {
		"sbx validate [sandbox.json]",
		"Check a spec and create nothing. Every refusal names the field it came from.",
		"sbx validate",
	},
	"exec": {
		"sbx exec [-t] <sandbox> <service> <command>...",
		"Run a command inside a service. Piped stdin reaches it, and sbx exits with its status.\n" +
			"-t attaches a terminal, for a shell or a REPL.",
		"sbx exec main postgres psql -U app -d app",
	},
	"logs": {
		"sbx logs <sandbox> [service] [--tail N] [-f]",
		"What a service printed. Every service if you name none. Reading logs does not wake\n" +
			"anything - watching a sandbox is not using it.",
		"sbx logs feature-x postgres -f",
	},
	"cp": {
		"sbx cp <sandbox> <service> <src> <dst>",
		"Copy a file in or out. A path inside the service is prefixed with a colon.",
		"sbx cp main postgres ./schema.sql :/tmp/schema.sql",
	},
	"pack": {
		"sbx pack [service] [--spec sandbox.json] [--out DIR] [--version vX.Y.Z]",
		"Build contexts for a platform that takes one container and one HTTP port.\n\n" +
			"A sandbox is normally a set of containers on a machine sbx controls. A PaaS gives\n" +
			"neither, so this writes the image that fits it: the workload exactly as it was, plus\n" +
			"sbx carrying its ports over the one port the platform routes. Deploy that image with\n" +
			"SBX_CONNECT_TOKEN set, then `sbx connect` turns it back into ordinary local ports.\n\n" +
			"The generated image starts the base image's own process, read out of the image rather\n" +
			"than guessed - so it works for whatever you packed, not just for postgres.\n\n" +
			"The image installs sbx at a release: this one, or --version. A source build has no\n" +
			"published version to install, so it needs --version.",
		"sbx pack db --spec sandbox.json",
	},
	"connect": {
		"sbx connect <url> [<url> ...] [--sandbox NAME] [--port-offset N|LABEL=N]",
		"Local ports for a sandbox that is running somewhere else.\n\n" +
			"Point it at a deployment running `sbx serve --connect-addr` and it opens a listener\n" +
			"for every service that deployment fronts, on the SAME port numbers - so the `sbx env`\n" +
			"block from over there is correct here, and psql connects without knowing any of this\n" +
			"happened. Everything travels over the one HTTP endpoint the platform gives you.\n\n" +
			"Give it several. A platform that runs one container per service spreads a sandbox\n" +
			"across several deployments, and naming them - db=https://... - puts them back\n" +
			"together as one local port map. Each keeps the image its spec named, which is what\n" +
			"packing them into a single container would cost.\n\n" +
			"SBX_CONNECT_TOKEN holds the token. A named deployment reads SBX_CONNECT_TOKEN_<NAME>\n" +
			"first, because two deployments usually have two tokens. The URL must be https\n" +
			"unless it is on this machine, since the token is what the whole tunnel rests on -\n" +
			"SBX_CONNECT_INSECURE=1 waives that. Use --port-offset if this\n" +
			"machine already runs its own `sbx serve` and owns those ports, or if two deployments\n" +
			"front the same port: --port-offset replica=1000 moves only that one, and\n" +
			"--port-offset 1000,replica=2000 moves everything with an exception.",
		"SBX_CONNECT_TOKEN=... sbx connect db=https://db.example.dev cache=https://cache.example.dev",
	},
	"url": {
		"sbx url <sandbox> <service> [--via cloudflared|ngrok|ssh] [--host-header rewrite|pass]",
		"A public link to a service, which wakes it when somebody opens it. For sharing a\n" +
			"branch preview with someone who cannot reach your laptop.\n" +
			"The service is sent Host: 127.0.0.1:<port>, because a dev server that checks the\n" +
			"header refuses the tunnel's own hostname - vite answers 403. --host-header pass\n" +
			"sends the public hostname instead, for a service that needs its real name.",
		"sbx url feature-x nginx",
	},
	"list": {
		"sbx list [--json]",
		"Every sandbox on this machine, its services, whether each is awake, and the address\n" +
			"to connect to. --json is the same thing for something that parses rather than\n" +
			"reads - an agent asking what exists should not be reading column widths.",
		"sbx list --json",
	},
	"rm": {
		"sbx rm <sandbox>",
		"Delete a sandbox and its data. There is no undo, and a snapshot is how you keep it.",
		"sbx rm feature-x",
	},
	"serve": {
		"sbx serve [--idle 5m] [--socket PATH] [--connect-addr ADDR] [--front NAME=PORT] [--only PREFIX] [--osb-addr ADDR]",
		"The daemon. It owns the ports `sbx env` hands out, wakes a sandbox when something\n" +
			"connects, and sleeps it after --idle. One per machine, not one per sandbox.\n" +
			"\n" +
			"--connect-addr serves the endpoint `sbx connect` dials, over one HTTP port -\n" +
			"which is all most platforms route. --front NAME=PORT offers a port that is not a\n" +
			"sandbox at all, so sbx can sit beside a workload in the same container and hand\n" +
			"that workload out. NAME=HOST:PORT fronts something this container can route to\n" +
			"and you cannot - a managed database on a private address - which widens what the\n" +
			"token gates, so front the ports you need and read SECURITY.md.\n" +
			"--behind-proxy is for when the platform terminates the TLS.\n" +
			"SBX_CONNECT_TOKEN must be set for any of it - it is the only thing standing\n" +
			"between the endpoint and whoever finds its URL.\n" +
			"\n" +
			"--only PREFIX (repeatable; a glob also works) makes this daemon ignore every\n" +
			"sandbox outside it: never fronted, woken, slept or removed. That is what lets a\n" +
			"second daemon - a test run - share an engine with somebody's live stack.\n" +
			"--osb-addr serves the OpenSandbox lifecycle API, always behind OPEN-SANDBOX-API-KEY:\n" +
			"--osb-key or SBX_OSB_KEY, else one generated once into ~/.sbx/osb/key. Loopback is\n" +
			"no protection on colima or Docker Desktop, where containers reach the host's\n" +
			"127.0.0.1; --osb-insecure-no-key turns the key off anyway, loopback only.\n" +
			"With --provider firecracker on a Mac or Windows the API runs in the helper VM and\n" +
			"is fronted here, key always on (no --osb-insecure-no-key) and no --osb-pool yet.",
		"sbx serve --idle 5m &",
	},
	"selftest": {
		"sbx selftest [--keep]",
		"Create a sandbox, let it sleep to zero, wake it with a socket and check its data\n" +
			"survived. Proves the whole cycle on this machine in about nine seconds.",
		"sbx selftest",
	},
	"templates": {
		"sbx templates",
		"The built-in specs, and the date their images were last pinned by digest. Any of\n" +
			"them works with nothing on disk: sbx create <name> --template <template>.",
		"sbx templates",
	},
	"ui": {
		"sbx ui [--connect <url> ...] [--sandbox NAME]",
		"A live dashboard: every sandbox, whether it is awake, what it is costing in cpu and\n" +
			"memory, and what the daemon has been doing. Wake, sleep, read logs and remove from\n" +
			"the keyboard. Where there is no terminal it prints the table once instead.\n\n" +
			"`v` folds the table into one line per sandbox - what it holds, how many of its\n" +
			"services are up, and what the whole thing is costing - since a sandbox is what\n" +
			"every other command here names. Enter and s then act on all of it.\n\n" +
			"`a` shows the machine instead: every container on it, ours or not, and what each\n" +
			"is holding. What is using the memory is rarely answered by the sandboxes alone.\n\n" +
			"--connect watches a deployed sbx rather than this machine, taking the same URLs\n" +
			"and tokens as sbx connect - several of them merge into one screen. Over connect\n" +
			"the same keys act on the deployment (wake, sleep, L limit, d remove, l logs), and\n" +
			"f forwards a service's ports to this machine so psql or redis-cli reaches it\n" +
			"without a second sbx connect. Each is authorised by the connect token.",
		"sbx ui --connect https://sbx.example.dev",
	},
	"supervise": {
		"sbx supervise <spec.json> [--env-file FILE] [--state-file FILE] [--rm] [--url URL] [--key KEY]",
		"Run one program in one sandbox from start to exit, for systemd or cron to own, and exit\n" +
			"with its status. The sandbox is verified before the program starts and deleted afterwards.\n" +
			"Needs `sbx serve --osb-addr` and docker on the same machine. Set hardening to agent-v1\n" +
			"to require the gVisor agent profile before loading the vault and starting the program.",
		"sbx supervise agent.json --env-file /run/agent.env",
	},
	"history": {
		"sbx history [sandbox] [--limit N] [--commands|--events] [--json]",
		"What happened, and who did it: commands that changed something, and every wake and\n" +
			"sleep the daemon recorded. Reads a file, so it works when docker does not.",
		"sbx history feature-x",
	},
}

// newFlagSet builds a flag set that explains itself.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ExitOnError)

	fs.Usage = func() {
		h, ok := help[name]
		out := fs.Output()

		if !ok {
			fmt.Fprintf(out, "Usage: sbx %s\n", name)
		} else {
			fmt.Fprintf(out, "%s\n\n%s\n", h.synopsis, h.about)
		}

		// Only print a flags section when there are flags, so commands that take none do not
		// show an empty heading.
		var flags int

		fs.VisitAll(func(*flag.Flag) { flags++ })

		if flags > 0 {
			fmt.Fprintf(out, "\nFlags:\n")
			fs.PrintDefaults()
		}

		if ok && h.example != "" {
			fmt.Fprintf(out, "\nExample:\n  %s\n", h.example)
		}
	}

	return fs
}

// helpWanted reports whether args are asking for help rather than for work, so that commands
// which take positional arguments can print their own help instead of "missing sandbox name".
func helpWanted(args []string) bool {
	for _, a := range args {
		switch a {
		case "-h", "--help", "help":
			return true
		}
	}

	return false
}

// missing is the error for a command invoked without its arguments.
//
// The bare "missing sandbox name" it replaces was correct and left the reader to go and find
// the syntax somewhere else, which is a round trip an error message exists to prevent.
func missing(command, what string) error {
	h, ok := help[command]
	if !ok {
		return fmt.Errorf("missing %s", what)
	}

	return fmt.Errorf("missing %s\n     usage: %s\n     e.g.:  %s",
		what, strings.TrimPrefix(h.synopsis, "sbx "), h.example)
}

// commandHelp prints one command's help to stdout, for `sbx <command> --help`.
func commandHelp(name string) {
	fs := newFlagSet(name)
	fs.SetOutput(os.Stdout)
	fs.Usage()
}
