package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A tenant change that the server confirmed must be there after the process is
// killed, with no shutdown code. This does not test the fsync: the operating
// system keeps what a killed process wrote. The power-cut tests of pkg/storage
// do that.

const (
	killSSN      = "123-45-6789"
	killPassword = "kill-test-admin-password"
)

// serverProcess is one start of the server binary on one data directory.
type serverProcess struct {
	t      *testing.T
	cmd    *exec.Cmd
	exited chan struct{}
	url    string
	log    string
	token  string
	client *http.Client
}

func startServer(t *testing.T, binary, dir, token string) *serverProcess {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	output, err := os.CreateTemp(dir, "server-*.log")
	if err != nil {
		t.Fatal(err)
	}
	// The process has its own handle after Start.
	defer func() { _ = output.Close() }()

	cmd := exec.Command(binary, "--host", "127.0.0.1", "--port", port, "--data", filepath.Join(dir, "data"))
	cmd.Dir = dir
	// A clean environment: a setting of the developer must not change the test.
	cmd.Env = []string{
		"HOME=" + dir,
		"JWT_SECRET=kill-test-secret-that-is-long-enough-for-hs256",
		"ADMIN_PASSWORD=" + killPassword,
		"RATE_LIMIT_ENABLED=false",
		"LICENSE_SERVER_URL=http://127.0.0.1:1",
	}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the server: %v", err)
	}
	p := &serverProcess{t: t, cmd: cmd, exited: make(chan struct{}), url: "http://127.0.0.1:" + port,
		log: output.Name(), token: token,
		client: &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				DialContext:       (&net.Dialer{Timeout: time.Second}).DialContext,
				DisableKeepAlives: true,
			},
		}}
	go func() {
		// The error is "signal: killed" by design. The log tells the rest.
		_ = cmd.Wait()
		close(p.exited)
	}()
	t.Cleanup(p.kill)
	p.waitReady()
	return p
}

func (p *serverProcess) waitReady() {
	p.t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		resp, err := p.client.Get(p.url + "/health")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		select {
		case <-p.exited:
			p.fail("the server stopped during its start")
		case <-deadline:
			p.fail("the server is not ready after 20 s")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (p *serverProcess) fail(reason string) {
	p.t.Helper()
	output, err := os.ReadFile(p.log)
	p.t.Fatalf("%s (log read: %v)\n%s", reason, err, output)
}

// kill sends SIGKILL to the process that this test started, and waits for it.
func (p *serverProcess) kill() {
	select {
	case <-p.exited:
		return
	default:
	}
	if err := p.cmd.Process.Kill(); err != nil {
		p.t.Logf("kill the server: %v", err)
	}
	<-p.exited
}

func (p *serverProcess) send(method, path, body, xTenant string) (int, string, error) {
	req, err := http.NewRequest(method, p.url+path, strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	if xTenant != "" {
		req.Header.Set("X-Tenant-ID", xTenant)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	data, err := io.ReadAll(resp.Body)
	if closeErr := resp.Body.Close(); err == nil {
		err = closeErr
	}
	return resp.StatusCode, string(data), err
}

func (p *serverProcess) want(code int, method, path, body, xTenant string) string {
	p.t.Helper()
	got, resp, err := p.send(method, path, body, xTenant)
	if err != nil || got != code {
		p.fail(fmt.Sprintf("%s %s = %d %s %v, want %d", method, path, got, resp, err, code))
	}
	return resp
}

// read returns what a client sees of the tenants, the policies and one query
// of the default tenant.
func (p *serverProcess) read() map[string]string {
	p.t.Helper()
	seen := make(map[string]string)
	get := func(key, path string) {
		code, body, err := p.send("GET", path, "", "")
		if err != nil {
			p.fail(fmt.Sprintf("GET %s: %v", path, err))
		}
		seen[key] = fmt.Sprintf("%d %s", code, body)
	}
	for _, id := range []string{"default", "acme", "beta", "flight"} {
		get("tenant "+id, "/api/v1/tenants/"+id)
		get("policy "+id, "/v1/compliance/masking-policy/"+id)
	}
	code, body, err := p.send("POST", "/query", `{"query":"MATCH (p:Person) RETURN p.ssn"}`, "default")
	if err != nil {
		p.fail(fmt.Sprintf("query: %v", err))
	}
	seen["query"] = fmt.Sprintf("%d clear=%v", code, strings.Contains(body, killSSN))
	return seen
}

// change is one confirmed change. want tells, for each thing that it changes,
// a text that a client must see after the restart. An empty text means the
// body of the answer to the change.
type change struct {
	method, path, body, xTenant string
	code                        int
	want                        map[string]string
}

func TestTenantChangesSurviveKill(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and starts the server binary")
	}
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SIGKILL")
	}
	binary := filepath.Join(t.TempDir(), "server")
	if output, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build the server: %v\n%s", err, output)
	}
	dir := t.TempDir()

	p := startServer(t, binary, dir, "")
	var login struct {
		AccessToken string `json:"access_token"`
	}
	answer := p.want(http.StatusOK, "POST", "/auth/login",
		`{"username":"admin","password":"`+killPassword+`"}`, "")
	if err := json.Unmarshal([]byte(answer), &login); err != nil || login.AccessToken == "" {
		t.Fatalf("no token in %q: %v", answer, err)
	}
	p.token = login.AccessToken
	p.want(http.StatusCreated, "POST", "/nodes", `{"labels":["Person"],"properties":{"ssn":"`+killSSN+`"}}`, "")
	p.want(http.StatusCreated, "POST", "/api/v1/tenants", `{"id":"flight","name":"Flight 0"}`, "")
	state := p.read()
	if state["query"] != "200 clear=true" {
		t.Fatalf("control: the query with no policy = %q, want the clear value", state["query"])
	}

	const policy = `{"properties":{"ssn":"full"}}`
	changes := []change{
		{"POST", "/v1/compliance/masking-policy", policy, "default", 200,
			map[string]string{"policy default": "", "query": "200 clear=false"}},
		{"POST", "/api/v1/tenants",
			`{"id":"acme","name":"Acme Corp","quota":{"max_nodes":7},"metadata":{"region":"au"}}`, "", 201,
			map[string]string{"tenant acme": ""}},
		{"POST", "/v1/compliance/masking-policy", policy, "acme", 200, map[string]string{"policy acme": ""}},
		{"PUT", "/api/v1/tenants/acme", `{"name":"Acme Renamed"}`, "", 200, map[string]string{"tenant acme": ""}},
		{"POST", "/api/v1/tenants/acme/suspend", "", "", 200,
			map[string]string{"tenant acme": `"status":"suspended"`}},
		{"POST", "/api/v1/tenants/acme/activate", "", "", 200,
			map[string]string{"tenant acme": `"status":"active"`}},
		{"POST", "/api/v1/tenants", `{"id":"beta","name":"Beta Corp","status":"suspended"}`, "", 201,
			map[string]string{"tenant beta": ""}},
		{"DELETE", "/api/v1/tenants/acme", "", "", 200,
			map[string]string{"tenant acme": `"status":"deleted"`, "policy acme": "404 "}},
		{"POST", "/api/v1/tenants/default/suspend", "", "", 200,
			map[string]string{"tenant default": `"status":"suspended"`, "query": "403 clear=false"}},
		{"POST", "/v1/compliance/masking-policy", policy, "beta", 200, map[string]string{"policy beta": ""}},
	}

	flight := "Flight 0"
	for i, c := range changes {
		answer := p.want(c.code, c.method, c.path, c.body, c.xTenant)

		// Each second run also kills the server while another change is on its
		// way. That change can be there after the restart or not.
		attempt := flight
		inFlight := make(chan struct{})
		if i%2 == 1 {
			attempt = fmt.Sprintf("Flight %d", i)
			go func(p *serverProcess) {
				defer close(inFlight)
				// An error is expected: the server dies during the request.
				_, _, _ = p.send("PUT", "/api/v1/tenants/flight", `{"name":"`+attempt+`"}`, "")
			}(p)
			time.Sleep(time.Duration(i) * time.Millisecond)
		} else {
			close(inFlight)
		}
		p.kill()
		<-inFlight

		p = startServer(t, binary, dir, p.token)
		got := p.read()
		for key, value := range got {
			want, changed := c.want[key]
			switch {
			case key == "tenant flight":
				if strings.Contains(value, `"name":"`+attempt+`"`) {
					flight = attempt
				} else if value != state[key] {
					t.Errorf("run %d: %s = %q, want the name %q or %q", i, key, value, attempt, flight)
				}
			case changed && want == "":
				if expected := fmt.Sprintf("%d %s", http.StatusOK, answer); value != expected {
					t.Errorf("run %d: %s after the kill:\n got %s\nwant %s", i, key, value, expected)
				}
			case changed:
				if !strings.Contains(value, want) {
					t.Errorf("run %d: %s after the kill = %q, want %q", i, key, value, want)
				}
			case value != state[key]:
				t.Errorf("run %d: %s changed:\n got %s\nwant %s", i, key, value, state[key])
			}
		}
		state = got
	}
}
