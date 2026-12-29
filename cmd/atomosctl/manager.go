package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/hwangtou/go-atomos/v3/internal/monitor"
)

//go:embed web/*
var assets embed.FS

type fleet struct {
	nodes                []string
	token, editor, admin string
	registry             []endpoint
	client               *http.Client
}

func newFleet(list string) (*fleet, error) {
	f := &fleet{token: strings.TrimSpace(os.Getenv("ATOMOS_DEBUG_TOKEN")), editor: strings.TrimSpace(os.Getenv("ATOMOS_EDITOR_TOKEN")), client: &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	f.admin = strings.TrimSpace(os.Getenv("ATOMOS_ADMIN_TOKEN"))
	if strings.HasPrefix(list, "@") {
		entries, e := registry(list[1:])
		if e != nil {
			return nil, e
		}
		f.registry = entries
		var origins []string
		for _, v := range entries {
			origins = append(origins, v.URL)
		}
		list = strings.Join(origins, ",")
	}
	for _, s := range strings.Split(list, ",") {
		if !strings.Contains(s, "://") {
			s = "http://" + s
		}
		u, err := url.Parse(s)
		if err != nil || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return nil, fmt.Errorf("provide comma-separated HTTP(S) node origins")
		}
		if u.Scheme != "https" && !(u.Scheme == "http" && (net.ParseIP(u.Hostname()).IsLoopback() || u.Hostname() == "localhost")) {
			return nil, fmt.Errorf("non-loopback nodes require HTTPS")
		}
		f.nodes = append(f.nodes, u.Scheme+"://"+u.Host)
	}
	return f, nil
}

func (f *fleet) request(ctx context.Context, i int, method, path, tag string, data []byte) (int, []byte) {
	if i < 0 || i >= len(f.nodes) {
		return 404, []byte("unknown node")
	}
	if len(f.registry) > 0 && path != "/runtime" {
		status, b := f.request(ctx, i, "GET", "/runtime", "", nil)
		var expected monitor.Node
		if status != 200 || json.Unmarshal(b, &expected) != nil || !f.matches(i, expected.Cosmos, expected.Node) {
			return 409, []byte("trusted registry identity unavailable or changed")
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, f.nodes[i]+path, bytes.NewReader(data))
	if err != nil {
		return 400, []byte("invalid address")
	}
	if f.token != "" {
		req.Header.Set("Authorization", "Bearer "+f.token)
	}
	if method == "POST" {
		if f.admin == "" || f.admin == f.token || f.admin == f.editor {
			return 403, []byte("a separate ATOMOS_ADMIN_TOKEN is required")
		}
		req.Header.Set("X-Atomos-Admin", f.admin)
		req.Header.Set("If-Match", tag)
	}
	if method == "PUT" {
		if f.editor == "" || f.editor == f.token || f.editor == f.admin {
			return 403, []byte("a separate ATOMOS_EDITOR_TOKEN is required")
		}
		req.Header.Set("X-Atomos-Editor", f.editor)
		req.Header.Set("If-Match", tag)
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return 502, []byte("node unreachable; refresh before retrying")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return 502, []byte("incomplete response")
	}
	return resp.StatusCode, b
}

type nodeResult struct {
	Missing []string
	Address string
	Error   string
	Runtime *monitor.Node
}

func (f *fleet) poll(ctx context.Context) []nodeResult {
	out := make([]nodeResult, len(f.nodes))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 16)
	for i, addr := range f.nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			status, b := f.request(ctx, i, "GET", "/runtime", "", nil)
			out[i].Address = addr
			var n monitor.Node
			if status != 200 || json.Unmarshal(b, &n) != nil || n.Node == "" {
				out[i].Error = fmt.Sprintf("Unavailable (HTTP %d)", status)
				return
			}
			if !f.matches(i, n.Cosmos, n.Node) {
				out[i].Error = "registry identity mismatch"
				return
			}
			n.Administer = n.Administer && f.admin != "" && f.admin != f.token && f.admin != f.editor
			for j := range n.Actors {
				n.Actors[j].Edit = n.Actors[j].Edit && f.editor != ""
			}
			out[i].Runtime = &n
		}()
	}
	wg.Wait()
	joinWaits(out)
	return out
}

func actorPath(element, atom string) string {
	return "/actor?" + url.Values{"element": {element}, "atom": {atom}}.Encode()
}

func managerCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 {
		return failUsage(stderr, "missing nodes")
	}
	f, err := newFleet(args[1])
	if err != nil {
		return fatal(stderr, err.Error())
	}
	switch args[0] {
	case "wait-move":
		return f.waitMove(args, stdout, stderr)
	case "cluster", "preview", "apply":
		return f.clusterCLI(args, stdout, stderr)
	case "ui":
		if len(args) != 2 {
			return failUsage(stderr, "ui expects the node list")
		}
		ln, e := net.Listen("tcp", "127.0.0.1:0")
		if e != nil {
			return fatal(stderr, e.Error())
		}
		var nonce [32]byte
		if _, e := rand.Read(nonce[:]); e != nil {
			ln.Close()
			return fatal(stderr, e.Error())
		}
		key := hex.EncodeToString(nonce[:])
		fmt.Fprintf(stdout, "Atomos console  http://%s/#%s\n", ln.Addr(), key)
		server := &http.Server{Handler: f.console(key), ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 8 * time.Second, IdleTimeout: 1 * time.Minute}
		if e := server.Serve(ln); e != http.ErrServerClosed {
			return fatal(stderr, e.Error())
		}
		return 0
	case "inspect", "edit":
		if len(f.nodes) != 1 || (args[0] == "inspect" && len(args) != 4) || (args[0] == "edit" && len(args) != 6) {
			return failUsage(stderr, "expected one address, element, atom and for edits revision and file")
		}
		atom := args[3]
		if atom == "-" {
			atom = ""
		}
		method, tag := "GET", ""
		var body []byte
		if args[0] == "edit" {
			method = "PUT"
			tag = strconv.Quote(args[4])
			input := os.Stdin
			if args[5] != "-" {
				input, err = os.Open(args[5])
				if err != nil {
					return fatal(stderr, err.Error())
				}
				defer input.Close()
			}
			body, err = io.ReadAll(io.LimitReader(input, (1<<20)+1))
			if err != nil || len(body) > 1<<20 || !json.Valid(body) {
				return fatal(stderr, "supply valid JSON up to 1 MiB")
			}
		}
		status, b := f.request(context.Background(), 0, method, actorPath(args[2], atom), tag, body)
		if status != 200 {
			return fatal(stderr, fmt.Sprintf("HTTP %d %s", status, strings.TrimSpace(string(b))))
		}
		if err := writeOutput(stdout, b); err != nil {
			return fatal(stderr, err.Error())
		}
		return 0
	default:
		if len(args) != 2 {
			return failUsage(stderr, "expected a node list")
		}
		for {
			rows := f.poll(context.Background())
			if args[0] == "snapshot" {
				if err := json.NewEncoder(stdout).Encode(rows); err != nil {
					return fatal(stderr, err.Error())
				}
			} else {
				w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
				fmt.Fprintln(w, "NODE\tELEMENT\tATOM\tSTATE\tQUEUE\tPENDING\tHANDLER\tBUSY MS")
				for _, r := range rows {
					if r.Error != "" {
						fmt.Fprintf(w, "%s\t-\t-\t%s\n", r.Address, r.Error)
						continue
					}
					n := r.Runtime
					fmt.Fprintf(w, "%q\t-\t-\t%s\t%d actors\t%d waits\t%d cycles\t%d timeouts\n", n.Node, n.State, len(n.Actors), len(n.Waits), n.Cycles, n.Timeouts)
					r := n.Readiness
					fmt.Fprintf(w, "  live=%t serving=%t placement=%t reasons=%q watch=%q age=%dms\n", r.Live, r.Serving, r.Placement, r.Reasons, r.WatchRevision, r.WatchAgeMS)
					for _, a := range n.Actors {
						fmt.Fprintf(w, "%q\t%q\t%q\t%s\t%d\t%d\t%q\t%d\n", n.Node, a.Element, a.Atom, a.State, a.Queue, a.Pending, a.Handling, a.BusyMS)
					}
					for _, v := range n.Waits {
						fmt.Fprintf(w, "  WAIT %q → %q %q %d ms\n", v.From, v.To, v.Method, v.ElapsedMS)
					}
				}
				if err := w.Flush(); err != nil {
					return fatal(stderr, err.Error())
				}
			}
			if args[0] != "watch" {
				for _, r := range rows {
					if r.Error != "" {
						return 1
					}
				}
				return 0
			}
			time.Sleep(2 * time.Second)
		}
	}
}

// Only a fixed node index is accepted. Never forward browser-selected origins,
// credentials, arbitrary paths, or redirects to the management network.
func (f *fleet) console(key string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; object-src 'none'; form-action 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		switch r.URL.Path {
		case "/", "/app.js", "/app.css":
			file := "web" + r.URL.Path
			if file == "web/" {
				file += "index.html"
			}
			b, _ := assets.ReadFile(file)
			w.Header().Set("Content-Type", map[string]string{"/": "text/html; charset=utf-8", "/app.css": "text/css", "/app.js": "text/javascript"}[r.URL.Path])
			w.Write(b)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+key)) != 1 {
			http.Error(w, "console session required", 401)
			return
		}
		if r.URL.Path == "/nodes" && r.Method == "GET" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(f.poll(r.Context()))
			return
		}
		if r.URL.Path == "/shard" {
			q := r.URL.Query()
			i, err := strconv.Atoi(q.Get("node"))
			if err != nil {
				http.Error(w, "invalid node", 400)
				return
			}
			status, b := f.shardRequest(r.Context(), i, r.Method, q.Get("target"), q.Get("shard"), q.Get("action"), r.Header.Get("If-Match"))
			if status == 200 {
				w.Header().Set("Content-Type", "application/json")
			}
			w.WriteHeader(status)
			_, _ = w.Write(b)
			return
		}
		if r.URL.Path != "/actor" || (r.Method != "GET" && r.Method != "PUT") {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		i, err := strconv.Atoi(q.Get("node"))
		if err != nil {
			http.Error(w, "invalid node", 400)
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "state too large", 413)
			return
		}
		status, b := f.request(r.Context(), i, r.Method, actorPath(q.Get("element"), q.Get("atom")), r.Header.Get("If-Match"), data)
		if status != 200 {
			http.Error(w, string(b), status)
			return
		}
		var v monitor.View
		if json.Unmarshal(b, &v) != nil {
			http.Error(w, "invalid response", 502)
			return
		}
		v.Editable = v.Editable && f.editor != ""
		w.Header().Set("Content-Type", "application/json")
		// Formatting JSON on the Go side preserves 64-bit numbers and decimals.
		var dataText bytes.Buffer
		if err := json.Indent(&dataText, v.Data, "", "  "); err != nil {
			http.Error(w, "invalid snapshot", 502)
			return
		}
		_ = json.NewEncoder(w).Encode(struct {
			Revision string
			Editable bool
			Text     string
			Profile  *monitor.Profile
		}{v.Revision, v.Editable, dataText.String(), v.Profile})
	})
}
