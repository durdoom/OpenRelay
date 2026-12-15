package admin

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"openrelay/internal/remotedeploy"
	"openrelay/internal/store"
)

// fakeDeployer records Params and replays canned steps.
type fakeDeployer struct {
	last  remotedeploy.Params
	steps []remotedeploy.Step
}

func (f *fakeDeployer) Deploy(p remotedeploy.Params) []remotedeploy.Step {
	f.last = p
	return f.steps
}

func okSteps() []remotedeploy.Step {
	return []remotedeploy.Step{
		{Name: "winrm", OK: true, Detail: "reachable"},
		{Name: "install", OK: true, Detail: "installed"},
		{Name: "verify", OK: true, Detail: "Running"},
	}
}

// newDeployTestServer builds the plane with an injectable deployer and a
// fixed advertised hub URL, and returns the server plus the store.
func newDeployTestServer(t *testing.T, dep Deployer, hubURL string) (*httptest.Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv, _, err := New(context.Background(), Deps{
		Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		RemoteDeploy: dep, HubURL: hubURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, st
}

// deployAuth walks the first-run wizard once and returns the session
// cookie for the deploy requests (setup runs exactly once per server).
func deployAuth(t *testing.T, ts *httptest.Server) *http.Cookie {
	t.Helper()
	_, authed := setupAdmin(t, ts)
	for _, c := range authed.Cookies() {
		if c.Name == "or_admin" {
			return c
		}
	}
	t.Fatal("setup confirm did not set or_admin")
	return nil
}

func deployReq(t *testing.T, ts *httptest.Server, cookie *http.Cookie, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest("POST", ts.URL+"/admin/api/deploy", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp2.Body.Close() }()
	b, _ := io.ReadAll(resp2.Body)
	return resp2.StatusCode, string(b)
}

func TestDeployEndpoint(t *testing.T) {
	dep := &fakeDeployer{steps: okSteps()}
	ts, _ := newDeployTestServer(t, dep, "http://192.168.1.10:8080")
	cookie := deployAuth(t, ts)
	status, body := deployReq(t, ts, cookie, `{"host":"PC-01","user":"PC-01\\admin","pass":"pw"}`)
	if status != http.StatusOK {
		t.Fatalf("status %d body %s", status, body)
	}
	if !strings.Contains(body, `"ok":true`) || !strings.Contains(body, `"verify"`) {
		t.Fatalf("body %s", body)
	}
	if dep.last.Host != "PC-01" || dep.last.User != `PC-01\admin` || dep.last.Pass != "pw" {
		t.Fatalf("params %+v", dep.last)
	}
	// The install script handed to the deployer carries the advertised
	// hub URL (the admin plane's own host must never leak in).
	if !strings.Contains(dep.last.InstallScript, "http://192.168.1.10:8080/ws") ||
		!strings.Contains(dep.last.InstallScript, "http://192.168.1.10:8080/dl/") {
		t.Fatalf("install script missing hub url: %.120s", dep.last.InstallScript)
	}
}

func TestDeployEndpointFailureSteps(t *testing.T) {
	dep := &fakeDeployer{steps: []remotedeploy.Step{
		{Name: "winrm", OK: false, Detail: "connection refused"},
	}}
	ts, _ := newDeployTestServer(t, dep, "http://192.168.1.10:8080")
	cookie := deployAuth(t, ts)
	status, body := deployReq(t, ts, cookie, `{"host":"PC-02","user":"admin","pass":"pw"}`)
	// A failed deploy is still a 200: the endpoint reports steps and the
	// operator reads them — the work itself failing IS the result.
	if status != http.StatusOK || !strings.Contains(body, `"ok":false`) {
		t.Fatalf("status %d body %s", status, body)
	}
}

func TestDeployEndpointBadInput(t *testing.T) {
	dep := &fakeDeployer{steps: okSteps()}
	ts, _ := newDeployTestServer(t, dep, "http://192.168.1.10:8080")
	cookie := deployAuth(t, ts)
	for _, body := range []string{
		`{"host":"","user":"u","pass":"p"}`,
		`{"host":"h","user":"","pass":"p"}`,
		`{"host":"h","user":"u","pass":""}`,
		`not json`,
	} {
		status, _ := deployReq(t, ts, cookie, body)
		if status != http.StatusBadRequest {
			t.Fatalf("%s: status %d", body, status)
		}
	}
}

func TestDeployEndpointNoHubURL(t *testing.T) {
	dep := &fakeDeployer{steps: okSteps()}
	ts, _ := newDeployTestServer(t, dep, "")
	cookie := deployAuth(t, ts)
	status, body := deployReq(t, ts, cookie, `{"host":"h","user":"u","pass":"p"}`)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status %d body %s", status, body)
	}
}

// deployerFunc adapts a closure to the Deployer interface: lets a test
// flip hub state (the agent registering) mid-deploy.
type deployerFunc func(remotedeploy.Params) []remotedeploy.Step

func (f deployerFunc) Deploy(p remotedeploy.Params) []remotedeploy.Step { return f(p) }

// shortOnlineWait shrinks the registration-verify budget for the test run.
func shortOnlineWait(t *testing.T) {
	t.Helper()
	oldWait, oldPoll := deployOnlineWait, deployOnlinePoll
	deployOnlineWait, deployOnlinePoll = 600*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { deployOnlineWait, deployOnlinePoll = oldWait, oldPoll })
}

// newDeployTestServerHub is newDeployTestServer with a scripted hub.
func newDeployTestServerHub(t *testing.T, dep Deployer, hub *fakeHub) (*httptest.Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv, _, err := New(context.Background(), Deps{
		Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Hub: hub, RemoteDeploy: dep, HubURL: "http://192.168.1.10:8080",
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, st
}

func TestDeployReportsDeviceOnline(t *testing.T) {
	shortOnlineWait(t)
	hub := &fakeHub{online: map[string]bool{}}
	var st *store.Store
	dep := deployerFunc(func(p remotedeploy.Params) []remotedeploy.Step {
		// The install worked: mimic the agent registering with the hub
		// (the hub writes the device row, then the device is online).
		if err := st.UpsertDevice(context.Background(), store.Device{ID: "d1aa", Name: "PC-01", Mode: "managed"}); err != nil {
			t.Errorf("upsert: %v", err)
		}
		hub.online["d1aa"] = true
		return okSteps()
	})
	ts, storeGot := newDeployTestServerHub(t, dep, hub)
	st = storeGot
	cookie := deployAuth(t, ts)
	status, body := deployReq(t, ts, cookie, `{"host":"PC-01","user":"admin","pass":"pw"}`)
	if status != http.StatusOK {
		t.Fatalf("status %d body %s", status, body)
	}
	if !strings.Contains(body, `"device online"`) || !strings.Contains(body, `"detail":"PC-01 (d1aa) online"`) {
		t.Fatalf("body %s", body)
	}
	if !strings.Contains(body, `"ok":true`) {
		t.Fatalf("body %s", body)
	}
}

func TestDeployDeviceOnlineTimeout(t *testing.T) {
	shortOnlineWait(t)
	hub := &fakeHub{online: map[string]bool{}}
	dep := deployerFunc(func(p remotedeploy.Params) []remotedeploy.Step { return okSteps() })
	ts, _ := newDeployTestServerHub(t, dep, hub)
	cookie := deployAuth(t, ts)
	status, body := deployReq(t, ts, cookie, `{"host":"PC-01","user":"admin","pass":"pw"}`)
	if status != http.StatusOK {
		t.Fatalf("status %d body %s", status, body)
	}
	// The service is installed and Running, but nothing registered: the
	// deploy must NOT report success (that silence cost a whole session).
	if !strings.Contains(body, `"ok":false`) {
		t.Fatalf("body %s", body)
	}
	if !strings.Contains(body, "service.log") {
		t.Fatalf("body missing the service.log hint: %s", body)
	}
}

func TestDeployRedeployAlreadyOnline(t *testing.T) {
	shortOnlineWait(t)
	hub := &fakeHub{online: map[string]bool{"h1": true}}
	dep := deployerFunc(func(p remotedeploy.Params) []remotedeploy.Step { return okSteps() })
	ts, st := newDeployTestServerHub(t, dep, hub)
	if err := st.UpsertDevice(context.Background(), store.Device{ID: "h1", Name: "PC-01", Mode: "managed"}); err != nil {
		t.Fatal(err)
	}
	cookie := deployAuth(t, ts)
	status, body := deployReq(t, ts, cookie, `{"host":"PC-01","user":"admin","pass":"pw"}`)
	if status != http.StatusOK {
		t.Fatalf("status %d body %s", status, body)
	}
	if !strings.Contains(body, `"ok":true`) || !strings.Contains(body, "PC-01 (h1) online") {
		t.Fatalf("body %s", body)
	}
}
