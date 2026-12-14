package remotedeploy

import (
	"errors"
	"strings"
	"testing"
)

// fakeRunner replays canned results per call index; commands are
// recorded for assertions.
type fakeRunner struct {
	calls   []string
	results []fakeResult
	idx     int
}

type fakeResult struct {
	stdout string
	stderr string
	exit   int
	err    error
}

func (f *fakeRunner) RunPS(script string) (string, string, int, error) {
	f.calls = append(f.calls, script)
	i := f.idx
	f.idx++
	if i >= len(f.results) {
		// Repeat the last result (the retry loop probes repeatedly).
		i = len(f.results) - 1
	}
	r := f.results[i]
	return r.stdout, r.stderr, r.exit, r.err
}

type fakeBootstrap struct {
	calls int
	err   error
}

func (f *fakeBootstrap) EnableWinRM(host, user, pass string) error {
	f.calls++
	return f.err
}

func fakeDeployer(runner *fakeRunner, boot Bootstrapper, probes int) *Deployer {
	return &Deployer{
		newRunner:  func(string, string, string) Runner { return runner },
		bootstrap:  boot,
		retryPause: 0,
		probes:     probes,
	}
}

func TestDeployWinRMReachable(t *testing.T) {
	runner := &fakeRunner{results: []fakeResult{
		{stdout: "ok"}, // probe
		{stdout: "OpenRelay agent installed as service OpenRelayAgent", exit: 0},
		{stdout: "True", exit: 0}, // verify
	}}
	d := fakeDeployer(runner, nil, 1)
	steps := d.Deploy(Params{
		Host: "PC-01", User: `PC-01\admin`, Pass: "pw",
		InstallScript: "PARAM-SCRIPT",
	})
	if len(steps) != 3 {
		t.Fatalf("steps %+v", steps)
	}
	for _, s := range steps {
		if !s.OK {
			t.Fatalf("step %s failed: %s", s.Name, s.Detail)
		}
	}
	// calls: probe, install, verify
	if len(runner.calls) != 3 {
		t.Fatalf("calls %d", len(runner.calls))
	}
	if !strings.Contains(runner.calls[1], "PARAM-SCRIPT") {
		t.Fatalf("install script not passed verbatim: %s", runner.calls[1][:80])
	}
	if !strings.Contains(runner.calls[2], "Get-Service") {
		t.Fatalf("verify script wrong: %s", runner.calls[2])
	}
}

func TestDeployBootstrapsWhenWinRMOff(t *testing.T) {
	runner := &fakeRunner{results: []fakeResult{
		{err: errors.New("connection refused")}, // first probe fails
		{stdout: "ok"},                          // probe after bootstrap
		{stdout: "installed", exit: 0},          // install
		{stdout: "True", exit: 0},               // verify
	}}
	boot := &fakeBootstrap{}
	d := fakeDeployer(runner, boot, 3)
	steps := d.Deploy(Params{
		Host: "PC-02", User: "admin", Pass: "pw",
		InstallScript: "PARAM-SCRIPT",
	})
	if boot.calls != 1 {
		t.Fatalf("bootstrap calls %d", boot.calls)
	}
	// winrm fails (off), bootstrap ok, winrm ok after enable, install,
	// verify.
	names := ""
	for i, s := range steps {
		wantOK := i != 0 // only the first probe is expected to fail
		if s.OK != wantOK {
			t.Fatalf("step %d %s ok=%v: %s", i, s.Name, s.OK, s.Detail)
		}
		names += s.Name + ","
	}
	if names != "winrm,bootstrap,winrm,install,verify," {
		t.Fatalf("step names %q", names)
	}
}

func TestDeployBootstrapFails(t *testing.T) {
	runner := &fakeRunner{results: []fakeResult{
		{err: errors.New("connection refused")},
	}}
	boot := &fakeBootstrap{err: errors.New("rpc port 135 unreachable")}
	d := fakeDeployer(runner, boot, 2)
	steps := d.Deploy(Params{
		Host: "PC-03", User: "admin", Pass: "pw",
		InstallScript: "PARAM-SCRIPT",
	})
	last := steps[len(steps)-1]
	if last.Name != "bootstrap" || last.OK {
		t.Fatalf("expected failed bootstrap step, got %+v", last)
	}
	if !strings.Contains(last.Detail, "135") {
		t.Fatalf("detail lost: %s", last.Detail)
	}
}

func TestDeployWinRMStillOffAfterBootstrap(t *testing.T) {
	runner := &fakeRunner{results: []fakeResult{
		{err: errors.New("connection refused")},
	}}
	d := fakeDeployer(runner, &fakeBootstrap{}, 3)
	steps := d.Deploy(Params{
		Host: "PC-04", User: "admin", Pass: "pw",
		InstallScript: "PARAM-SCRIPT",
	})
	last := steps[len(steps)-1]
	if last.Name != "winrm" || last.OK {
		t.Fatalf("expected failed winrm step, got %+v", last)
	}
	if !strings.Contains(last.Detail, "still unreachable") {
		t.Fatalf("detail lost: %s", last.Detail)
	}
}

func TestDeployInstallFails(t *testing.T) {
	runner := &fakeRunner{results: []fakeResult{
		{stdout: "ok"}, // probe
		{stderr: "Invoke-WebRequest failed", exit: 1}, // install fails
	}}
	d := fakeDeployer(runner, &fakeBootstrap{}, 1)
	steps := d.Deploy(Params{
		Host: "PC-05", User: "admin", Pass: "pw",
		InstallScript: "PARAM-SCRIPT",
	})
	last := steps[len(steps)-1]
	if last.Name != "install" || last.OK {
		t.Fatalf("expected failed install step, got %+v", last)
	}
	if !strings.Contains(last.Detail, "exit 1") {
		t.Fatalf("detail lost: %s", last.Detail)
	}
}

func TestDeployVerifyNotRunning(t *testing.T) {
	runner := &fakeRunner{results: []fakeResult{
		{stdout: "ok"},
		{stdout: "installed", exit: 0},
		{stdout: "Stopped", exit: 0}, // service there but not running
	}}
	d := fakeDeployer(runner, &fakeBootstrap{}, 1)
	steps := d.Deploy(Params{
		Host: "PC-06", User: "admin", Pass: "pw",
		InstallScript: "PARAM-SCRIPT",
	})
	last := steps[len(steps)-1]
	if last.Name != "verify" || last.OK {
		t.Fatalf("expected failed verify step, got %+v", last)
	}
}

func TestValidateRejectsBadInput(t *testing.T) {
	cases := []Params{
		{Host: "", User: "u", Pass: "p", InstallScript: "s"},
		{Host: "h", User: "", Pass: "p", InstallScript: "s"},
		{Host: "h", User: "u", Pass: "", InstallScript: "s"},
		{Host: "h", User: "u", Pass: "p", InstallScript: ""},
		{Host: "h\nline", User: "u", Pass: "p", InstallScript: "s"},
		{Host: "h", User: strings.Repeat("x", 300), Pass: "p", InstallScript: "s"},
	}
	for i, p := range cases {
		if err := validate(p); err == nil {
			t.Fatalf("case %d accepted", i)
		}
	}
	if err := validate(Params{Host: "h", User: "u", Pass: "p", InstallScript: "s"}); err != nil {
		t.Fatalf("good params rejected: %v", err)
	}
}

func TestPsSingleQuoteEscapes(t *testing.T) {
	if got := psSingleQuote("it's"); got != "'it''s'" {
		t.Fatalf("got %q", got)
	}
}
