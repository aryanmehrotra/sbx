package jupyter

import (
	"encoding/json"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// defaultRuntimeFiles matches the server files of an image that makes its own token.
// opensandbox/code-interpreter from v1.2.0 generates one per sandbox when JUPYTER_TOKEN is
// unset, and writes it only to Jupyter's runtime directory.
const defaultRuntimeFiles = "/tmp/opensandbox-jupyter.*/jpserver-*.json"

// maxRuntimeFile bounds what is read from a file the sandbox can write.
const maxRuntimeFile = 64 << 10

// token is the configured token, or the one the running server wrote to disk. The file is read
// on each call: it appears after the sandbox starts and changes when Jupyter restarts.
func (r *rest) token() string {
	if r.fixedToken != "" || r.runtimeFiles == "" || !isLoopback(r.base) {
		return r.fixedToken
	}

	return discoverToken(r.runtimeFiles, r.base.Port())
}

// isLoopback keeps a token found on this machine from being sent to another one.
func isLoopback(u *url.URL) bool {
	if u.Hostname() == "localhost" {
		return true
	}

	ip := net.ParseIP(u.Hostname())

	return ip != nil && ip.IsLoopback()
}

// discoverToken returns the token of the newest server file for port, or "".
func discoverToken(pattern, port string) string {
	paths, err := filepath.Glob(pattern)
	if err != nil {
		return ""
	}

	var (
		token  string
		newest time.Time
	)

	for _, p := range paths {
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() || info.ModTime().Before(newest) {
			continue
		}

		if t := readToken(p, port); t != "" {
			token, newest = t, info.ModTime()
		}
	}

	return token
}

func readToken(path, port string) string {
	f, err := openServerFile(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return ""
	}

	var server struct {
		Port  int    `json:"port"`
		Token string `json:"token"`
	}

	if err := json.NewDecoder(io.LimitReader(f, maxRuntimeFile)).Decode(&server); err != nil {
		return ""
	}

	if strconv.Itoa(server.Port) != port {
		return ""
	}

	return server.Token
}
