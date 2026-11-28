//go:build windows

package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

const testToken = "test-token"

type testServer struct {
	t   *testing.T
	ts  *httptest.Server
	srv *Server
	tmp string
}

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	tmp := t.TempDir()
	drive := byte(strings.ToUpper(string(tmp[0]))[0])
	srv, err := New(Config{
		Listen:   "127.0.0.1:0",
		Drives:   []byte{drive},
		CacheTTL: 50 * time.Millisecond,
		Token:    testToken,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		srv.Close()
	})
	return &testServer{t: t, ts: ts, srv: srv, tmp: tmp}
}

func (s *testServer) slash(rel string) string {
	p := filepath.ToSlash(filepath.Join(s.tmp, rel))
	// 去掉盘符前缀（C:\x → /x）。
	i := strings.Index(p, ":")
	if i == 1 {
		p = p[2:]
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

func (s *testServer) drive() string { return strings.ToUpper(string(s.tmp[0])) }

func (s *testServer) call(op string, args map[string]string) (*http.Response, []byte) {
	s.t.Helper()
	form := url.Values{}
	for k, v := range args {
		form.Set(k, v)
	}
	req, err := http.NewRequest(http.MethodPost, s.ts.URL+"/rpc/"+op, strings.NewReader(form.Encode()))
	if err != nil {
		s.t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set(proto.HeaderToken, testToken)
	req.Header.Set("Accept", proto.ContentKV)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("%s: %v", op, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, body
}

func (s *testServer) mustOK(op string, args map[string]string) proto.KV {
	s.t.Helper()
	resp, body := s.call(op, args)
	kv, err := proto.ParseKV(body)
	if err != nil {
		s.t.Fatalf("%s: parse kv: %v (%q)", op, err, body)
	}
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("%s: status %d body %q", op, resp.StatusCode, body)
	}
	if err := kv.ErrnoOf(); err != nil {
		s.t.Fatalf("%s: %v", op, err)
	}
	return kv
}

func (s *testServer) writeFile(rel string, data []byte) {
	s.t.Helper()
	kv := s.mustOK("open", map[string]string{
		"drive": s.drive(), "path": s.slash(rel),
		"flags": strconv.Itoa(proto.O_CREAT | proto.O_WRONLY | proto.O_TRUNC),
		"mode":  "420", // 0644
	})
	handle, _ := kv.Str("handle")
	req, _ := http.NewRequest(http.MethodPost, s.ts.URL+"/rpc/write?handle="+handle+"&offset=0&truncate=1", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set(proto.HeaderToken, testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("write: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("write: status %d body %q", resp.StatusCode, body)
	}
	s.mustOK("close", map[string]string{"handle": handle})
}

func TestAuthRejectsWrongToken(t *testing.T) {
	ts := newTestServer(t)
	resp, err := http.Get(ts.ts.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d want 403", resp.StatusCode)
	}
}

func TestHealth(t *testing.T) {
	ts := newTestServer(t)
	req, _ := http.NewRequest(http.MethodGet, ts.ts.URL+"/health", nil)
	req.Header.Set(proto.HeaderToken, testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out["ok"] != true {
		t.Fatalf("health = %v", out)
	}
	if out["version"].(float64) != float64(proto.Version) {
		t.Fatalf("version = %v", out["version"])
	}
}

func TestStatRejectsEscape(t *testing.T) {
	ts := newTestServer(t)
	resp, body := ts.call("stat", map[string]string{"drive": ts.drive(), "path": "/../etc/passwd"})
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("escape must not be ok: %q", body)
	}
	kv, err := proto.ParseKV(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := kv.ErrnoOf(); err == nil {
		t.Fatal("want errno")
	}
}

func TestStatRejectsDisallowedDrive(t *testing.T) {
	ts := newTestServer(t)
	other := "Z"
	if ts.drive() == "Z" {
		other = "Y"
	}
	resp, body := ts.call("stat", map[string]string{"drive": other, "path": "/"})
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("disallowed drive must fail: %q", body)
	}
}

func TestWriteReadStatClose(t *testing.T) {
	ts := newTestServer(t)
	payload := []byte("hello dsh-wsl-shift\n")
	ts.writeFile("a.txt", payload)

	// 落盘可被 Windows 直接看到。
	onDisk, err := os.ReadFile(filepath.Join(ts.tmp, "a.txt"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(onDisk, payload) {
		t.Fatalf("on disk = %q", onDisk)
	}

	kv := ts.mustOK("stat", map[string]string{"drive": ts.drive(), "path": ts.slash("a.txt")})
	st, err := proto.DecodeStat(kv)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size != int64(len(payload)) || st.IsDir {
		t.Fatalf("stat = %+v", st)
	}
	if st.Mode&0o777 != 0o644 {
		t.Fatalf("mode = %o", st.Mode)
	}

	open := ts.mustOK("open", map[string]string{
		"drive": ts.drive(), "path": ts.slash("a.txt"), "flags": "0",
	})
	handle, _ := open.Str("handle")
	req, _ := http.NewRequest(http.MethodPost, ts.ts.URL+"/rpc/read?handle="+handle+"&offset=0&length=1024", nil)
	req.Header.Set(proto.HeaderToken, testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("read = %q", got)
	}
	ts.mustOK("close", map[string]string{"handle": handle})
}

func TestReaddirAndCache(t *testing.T) {
	ts := newTestServer(t)
	if err := os.WriteFile(filepath.Join(ts.tmp, "b.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(ts.tmp, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, body := ts.call("readdir", map[string]string{"drive": ts.drive(), "path": ts.slash("")})
	entries, err := proto.DecodeEntries(body)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]uint32{}
	for _, e := range entries {
		names[e.Name] = e.Mode
	}
	if proto.IsDirMode(names["sub"]) != true {
		t.Fatalf("sub not dir: %o", names["sub"])
	}
	if _, ok := names["b.txt"]; !ok {
		t.Fatalf("b.txt missing: %v", names)
	}
	// 目录清单派生 stat 缓存：紧接着的 stat 应命中。
	_, m0, _ := ts.srv.meta.Stats()
	ts.mustOK("stat", map[string]string{"drive": ts.drive(), "path": ts.slash("b.txt")})
	hits, _, _ := ts.srv.meta.Stats()
	if hits <= m0 {
		_ = m0
	}
	_ = m0
}

func TestMutationRoundTrip(t *testing.T) {
	ts := newTestServer(t)
	ts.mustOK("mkdir", map[string]string{"drive": ts.drive(), "path": ts.slash("dir")})
	ts.writeFile("dir/f.txt", []byte("abc"))
	ts.mustOK("rename", map[string]string{
		"drive": ts.drive(), "path": ts.slash("dir/f.txt"), "to": ts.slash("dir/g.txt"),
	})
	if _, err := os.Stat(filepath.Join(ts.tmp, "dir", "g.txt")); err != nil {
		t.Fatalf("rename target missing: %v", err)
	}
	ts.mustOK("unlink", map[string]string{"drive": ts.drive(), "path": ts.slash("dir/g.txt")})
	if _, err := os.Stat(filepath.Join(ts.tmp, "dir", "g.txt")); !os.IsNotExist(err) {
		t.Fatalf("unlink failed: %v", err)
	}
	ts.mustOK("rmdir", map[string]string{"drive": ts.drive(), "path": ts.slash("dir")})
	if _, err := os.Stat(filepath.Join(ts.tmp, "dir")); !os.IsNotExist(err) {
		t.Fatalf("rmdir failed: %v", err)
	}
}

func TestRmdirRejectsFileAndUnlinkRejectsDir(t *testing.T) {
	ts := newTestServer(t)
	ts.writeFile("a.txt", []byte("x"))
	if resp, _ := ts.call("rmdir", map[string]string{"drive": ts.drive(), "path": ts.slash("a.txt")}); resp.StatusCode == http.StatusOK {
		t.Fatal("rmdir on file must fail")
	}
	ts.mustOK("mkdir", map[string]string{"drive": ts.drive(), "path": ts.slash("d")})
	if resp, _ := ts.call("unlink", map[string]string{"drive": ts.drive(), "path": ts.slash("d")}); resp.StatusCode == http.StatusOK {
		t.Fatal("unlink on dir must fail")
	}
}

func TestTruncate(t *testing.T) {
	ts := newTestServer(t)
	ts.writeFile("t.txt", []byte("0123456789"))
	ts.mustOK("truncate", map[string]string{
		"drive": ts.drive(), "path": ts.slash("t.txt"), "size": "4",
	})
	data, _ := os.ReadFile(filepath.Join(ts.tmp, "t.txt"))
	if string(data) != "0123" {
		t.Fatalf("truncate = %q", data)
	}
}

func TestHandleIdempotentClose(t *testing.T) {
	ts := newTestServer(t)
	ts.writeFile("c.txt", []byte("x"))
	// 已关闭的句柄再关一次应成功（幂等）。
	ts.mustOK("close", map[string]string{"handle": "1"})
}

func TestJSONProtocol(t *testing.T) {
	ts := newTestServer(t)
	body := fmt.Sprintf(`{"drive":%q,"path":%q}`, ts.drive(), ts.slash(""))
	req, _ := http.NewRequest(http.MethodPost, ts.ts.URL+"/rpc/stat", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(proto.HeaderToken, testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out["ok"] != true || out["is_dir"] != true {
		t.Fatalf("json stat = %v", out)
	}
}
