package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFleet(t *testing.T) {
	t.Setenv("ATOMOS_EDITOR_TOKEN", "editor")
	t.Setenv("ATOMOS_DEBUG_TOKEN", "reader")
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer reader" {
			t.Error("missing read credential")
		}
		if r.Method != "PUT" && r.Header.Get("X-Atomos-Editor") != "" {
			t.Error("editor credential leaked to read")
		}
		switch r.URL.Path {
		case "/runtime":
			io.WriteString(w, `{"Node":"n1","Readiness":{"Live":true,"Reasons":["ownership_watch_stale"],"WatchAgeMS":4100,"WatchRevision":"9007199254740993"},"Actors":[{"Atom":"a","Edit":true}]}`)
		case "/actor":
			if r.URL.Query().Get("element") != "E" || r.URL.Query().Get("atom") != "a" {
				t.Error("actor path")
			}
			if r.Method == "PUT" && (r.Header.Get("X-Atomos-Editor") != "editor" || r.Header.Get("If-Match") != "\"v1\"") {
				t.Error("edit headers")
			}
			io.WriteString(w, `{"Revision":"v1","Editable":true,"Data":{"balance":9007199254740993}}`)
		default:
			t.Errorf("wrong endpoint %q", r.URL.Path)
		}
	}))
	defer node.Close()
	var output strings.Builder
	if code := managerCLI([]string{"list", node.URL}, &output, &output); code != 0 {
		t.Fatalf("list failed: %s", output.String())
	}
	for _, field := range []string{"live=true serving=false placement=false", "ownership_watch_stale", "9007199254740993", "4100ms"} {
		if !strings.Contains(output.String(), field) {
			t.Fatalf("missing %q in %s", field, output.String())
		}
	}
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, node.URL+"/runtime", 302) }))
	defer down.Close()
	f, e := newFleet(node.URL + "," + down.URL)
	if e != nil {
		t.Fatal(e)
	}
	rows := f.poll(t.Context())
	if len(rows) != 2 || rows[0].Runtime == nil || rows[1].Error == "" {
		t.Fatalf("partial failure: %+v", rows)
	}
	handler := f.console("key")
	for _, tc := range []struct {
		method, path, key string
		want              int
	}{
		{"GET", "/nodes", "", 401}, {"GET", "/nodes", "key", 200}, {"GET", "/actor?node=-1", "key", 404},
		{"PUT", "/actor?node=0&element=E&atom=a", "key", 200}, {"GET", "/actor?node=0&element=E&atom=a", "key", 200}} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+tc.key)
		req.Header.Set("If-Match", `"v1"`)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != tc.want {
			t.Errorf("%s got %d", tc.path, out.Code)
		}
		if out.Code == 200 && strings.HasPrefix(tc.path, "/actor") {
			var v struct{ Text string }
			if json.Unmarshal(out.Body.Bytes(), &v) != nil || !strings.Contains(v.Text, "9007199254740993") {
				t.Fatalf("lost precision: %s", out.Body)
			}
		}
	}
	if _, err := newFleet("http://example.com"); err == nil {
		t.Fatal("insecure remote origin allowed")
	}
}
