package main

// -mock-apis (card CS8): the real AWS, Azure and GCP adapters run against
// the in-process provider API mocks (internal/cloud/{aws/awsmock,
// azure/azuremock,gcp/gcpmock}, the same mocks the adapters' tests use),
// each served on its own 127.0.0.1 listener. A walkthrough create then
// exercises the adapters' real requests: security groups / NSGs / firewall
// rules, DryRun probes, ARM templates and Compute payloads. Every provider
// call is appended to <dir>/requests.jsonl with secrets redacted. An
// instance "boots" like the fake Boot does: it parses the controller's
// first-boot script from its user data / customData / startup script and
// enrolls with the invitation token through the node listener.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/aws"
	"eridian/internal/cloud/aws/awsmock"
	"eridian/internal/cloud/azure"
	"eridian/internal/cloud/azure/azuremock"
	"eridian/internal/cloud/gcp"
	"eridian/internal/cloud/gcp/gcpmock"
	"eridian/internal/enroll"
)

// mockAPIs is the three mocks, their loopback servers and the request log.
type mockAPIs struct {
	AWS   *awsmock.Server
	Azure *azuremock.Server
	GCP   *gcpmock.Server
	URLs  map[string]string // provider -> base URL
	Log   *requestLog

	servers   []*http.Server
	providers []cloud.Provider
}

// mockCredentials writes the adapter credential files the mocks accept
// (fixture identities, never real keys) and returns controller.cloud
// credentials. aws-legacy starts valid; rotateLegacy breaks it.
func mockCredentials(dir string) []map[string]any {
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, "creds", name+".json")
		must(os.WriteFile(p, data, 0o600))
		return p
	}
	awsCred := func(secret string, extra map[string]any) []byte {
		c := map[string]any{"access_key_id": awsmock.AccessKey, "secret_access_key": secret, "regions": []string{"us-east-1", "eu-central-1"}}
		for k, v := range extra {
			c[k] = v
		}
		b, _ := json.Marshal(c)
		return b
	}
	return []map[string]any{
		{"name": "aws-sandbox", "provider": "aws", "file": write("aws-sandbox", awsCred(awsmock.Secret, nil))},
		{"name": "aws-legacy", "provider": "aws", "file": write("aws-legacy", awsCred(awsmock.Secret, nil))},
		{"name": "azure-dev", "provider": "azure", "file": write("azure-dev", azuremock.CredentialJSON(""))},
		{"name": "gcp-demo", "provider": "gcp", "file": write("gcp-demo", gcpmock.CredentialJSON(map[string]any{
			"zones": []string{"us-central1-a", "us-central1-b", "europe-west4-a"}}))},
		// ST2: allow-lists in an older credential file move into the
		// account's settings when it connects.
		{"name": "aws-allowlists", "provider": "aws", "file": write("aws-allowlists", awsCred(awsmock.Secret,
			map[string]any{"instance_types": []string{"t3.medium", "m7i.large"}}))},
	}
}

// rotateLegacyMock makes aws-legacy's secret wrong (rotated at the
// provider): the mock rejects its signatures.
func rotateLegacyMock(dir string) {
	b, _ := json.Marshal(map[string]any{"access_key_id": awsmock.AccessKey, "secret_access_key": "rotated-elsewhere-0000000000000000",
		"regions": []string{"us-east-1"}})
	must(os.WriteFile(filepath.Join(dir, "creds", "aws-legacy.json"), b, 0o600))
}

// startMockAPIs serves the mocks on 127.0.0.1 and returns the real
// adapters pointed at them. Instances boot by enrolling under
// dir/nodes/<provider>/<instance>.
func startMockAPIs(ctx context.Context, dir string) (*mockAPIs, error) {
	rl, err := openRequestLog(filepath.Join(dir, "requests.jsonl"))
	if err != nil {
		return nil, err
	}
	m := &mockAPIs{AWS: awsmock.New(), Azure: azuremock.New(), GCP: gcpmock.New(), URLs: map[string]string{}, Log: rl}
	// Larger pages than the tests use: fewer calls in the log, same API.
	m.AWS.PageSize = 50
	m.GCP.SKUPageSize = 50
	m.Azure.Errorf = func(format string, args ...any) { log.Printf("azure mock: "+format, args...) }
	for _, p := range []struct {
		name string
		h    http.Handler
	}{{"aws", m.AWS}, {"azure", m.Azure}, {"gcp", m.GCP}} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			m.Close()
			return nil, err
		}
		srv := &http.Server{Handler: rl.wrap(p.name, p.h), ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = srv.Serve(ln) }()
		m.servers = append(m.servers, srv)
		m.URLs[p.name] = "http://" + ln.Addr().String()
	}
	m.Azure.URL, m.GCP.URL = m.URLs["azure"], m.URLs["gcp"]
	hc := &http.Client{Timeout: 30 * time.Second}
	m.providers = []cloud.Provider{
		aws.New(aws.Options{Endpoint: awsmock.Endpoint(m.URLs["aws"]), HTTPClient: hc, Backoff: 100 * time.Millisecond}),
		azure.New(azure.Options{LoginURL: m.URLs["azure"] + "/login", ManagementURL: m.URLs["azure"] + "/arm",
			PricesURL: m.URLs["azure"] + "/prices", HTTPClient: hc, Backoff: 100 * time.Millisecond,
			PollInterval: 500 * time.Millisecond, MaxPoll: 2 * time.Second}),
		gcp.New(gcp.Options{Endpoint: gcpmock.Endpoint(m.URLs["gcp"]), HTTPClient: hc, Backoff: 100 * time.Millisecond,
			OpPoll: 300 * time.Millisecond}),
	}
	boot := func(provider, id, script, arch string) {
		go func() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			bootEnroll(ctx, dir, provider, id, script, arch)
		}()
	}
	m.AWS.OnRun = func(inst awsmock.Inst) {
		m.AWS.SetState(inst.ID, "running")
		arch := "amd64"
		if strings.HasPrefix(awsmock.ImageArch(inst.Params.Get("ImageId")), "arm64") {
			arch = "arm64"
		}
		boot("aws", inst.ID, inst.UserData, arch)
	}
	m.Azure.OnDeploy = func(d azuremock.Deployment) {
		arch := "amd64"
		if b, _ := json.Marshal(d.Body); bytes.Contains(bytes.ToLower(b), []byte("arm64")) {
			arch = "arm64"
		}
		boot("azure", d.Name, d.CustomData, arch)
	}
	m.GCP.OnInsert = func(inst gcpmock.Inst) {
		arch := "amd64"
		if len(inst.Body.Disks) > 0 && strings.Contains(inst.Body.Disks[0].InitializeParams.SourceImage, "arm64") {
			arch = "arm64"
		}
		boot("gcp", inst.Name, inst.Script, arch)
	}
	return m, nil
}

// Providers are the real adapters wired to the mocks.
func (m *mockAPIs) Providers() []cloud.Provider { return m.providers }

func (m *mockAPIs) Close() {
	for _, s := range m.servers {
		_ = s.Close()
	}
	if m.Log != nil {
		m.Log.Close()
	}
}

// bootstrapInfo is what a first-boot script tells the instance.
type bootstrapInfo struct {
	URL, Token, Name, OS string
	Roles                []apiv1.Role
}

var (
	shVarRe    = regexp.MustCompile(`(?m)^(url|roles|name)='([^']*)'$`)
	psVarRe    = regexp.MustCompile(`\$(url|roles|name) = '([^']*)'`)
	psTokenRe  = regexp.MustCompile(`WriteAllText\(\$tok, '([^']*)'\)`)
	shTokenTag = "<<'ERIDIAN_TOKEN_EOF'\n"
)

// parseBootstrap reads the controller's Linux shell or Windows PowerShell
// first-boot script (cloud.LinuxUserData / WindowsUserData).
func parseBootstrap(script string) (bootstrapInfo, bool) {
	var b bootstrapInfo
	vars := map[string]string{}
	if _, rest, ok := strings.Cut(script, shTokenTag); ok {
		b.OS = "linux"
		b.Token, _, _ = strings.Cut(rest, "\n")
		for _, m := range shVarRe.FindAllStringSubmatch(script, -1) {
			vars[m[1]] = m[2]
		}
	} else if m := psTokenRe.FindStringSubmatch(script); m != nil {
		b.OS = "windows"
		b.Token = m[1]
		for _, m := range psVarRe.FindAllStringSubmatch(script, -1) {
			vars[m[1]] = m[2]
		}
	} else {
		return b, false
	}
	b.URL, b.Name = vars["url"], vars["name"]
	for _, r := range strings.Split(vars["roles"], ",") {
		if r != "" {
			b.Roles = append(b.Roles, apiv1.Role(r))
		}
	}
	return b, b.URL != "" && b.Token != ""
}

func bootEnroll(ctx context.Context, dir, provider, id, script, arch string) {
	b, ok := parseBootstrap(script)
	if !ok {
		log.Printf("%s %s: no first-boot script in the instance's user data", provider, id)
		return
	}
	c := enroll.NewClient(filepath.Join(dir, "nodes", provider, id), b.URL, nil)
	if _, err := c.Enroll(ctx, b.Token, enroll.EnrollInfo{Hostname: id, Name: b.Name,
		Platform: apiv1.Platform{OS: b.OS, Arch: arch}, Roles: b.Roles, Version: "1.4.2"}); err != nil && ctx.Err() == nil {
		log.Printf("%s %s: enroll: %v", provider, id, err)
	}
}

// ---- request log ----

// requestLog appends one JSON line per provider API call.
type requestLog struct {
	mu   sync.Mutex
	f    *os.File
	seq  int
	Path string
}

// callRecord is one logged provider call. Headers are not logged (they
// carry signatures and bearer tokens); bodies and parameters are redacted.
type callRecord struct {
	Seq      int               `json:"seq"`
	Time     string            `json:"time"`
	Provider string            `json:"provider"`
	Method   string            `json:"method"`
	Path     string            `json:"path"`
	Action   string            `json:"action"`
	Status   int               `json:"status"`
	Query    map[string]string `json:"query,omitempty"`
	Params   map[string]any    `json:"params,omitempty"` // form-encoded body
	Body     any               `json:"body,omitempty"`   // JSON body
}

func openRequestLog(path string) (*requestLog, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	return &requestLog{f: f, Path: path}, nil
}

func (l *requestLog) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = l.f.Close()
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// wrap logs every request h answers for provider.
func (l *requestLog) wrap(provider string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		sw := &statusWriter{ResponseWriter: w}
		h.ServeHTTP(sw, r)
		rec := describeCall(provider, r, body)
		rec.Status = sw.status
		l.write(rec)
	})
}

func (l *requestLog) write(rec callRecord) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	rec.Seq = l.seq
	rec.Time = time.Now().UTC().Format(time.RFC3339Nano)
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_, _ = l.f.Write(append(b, '\n'))
}

// describeCall names the API operation and keeps its redacted parameters.
func describeCall(provider string, r *http.Request, body []byte) callRecord {
	rec := callRecord{Provider: provider, Method: r.Method, Path: r.URL.Path}
	if q := r.URL.Query(); len(q) > 0 {
		rec.Query = map[string]string{}
		for k := range q {
			rec.Query[k] = fmt.Sprint(redactString(k, q.Get(k)))
		}
	}
	ct := r.Header.Get("Content-Type")
	switch {
	case len(body) == 0:
	case strings.HasPrefix(ct, "application/x-www-form-urlencoded"):
		if form, err := url.ParseQuery(string(body)); err == nil {
			rec.Params = map[string]any{}
			for k, v := range form {
				if len(v) == 1 {
					rec.Params[k] = redactString(k, v[0])
				} else {
					var vs []any
					for _, x := range v {
						vs = append(vs, redactString(k, x))
					}
					rec.Params[k] = vs
				}
			}
		}
	default:
		var v any
		if json.Unmarshal(body, &v) == nil {
			rec.Body = redact("", v)
		} else {
			rec.Body = fmt.Sprintf("[%d bytes, not JSON]", len(body))
		}
	}
	switch provider {
	case "aws":
		if a, ok := rec.Params["Action"].(string); ok {
			rec.Action = a
		} else if t := r.Header.Get("X-Amz-Target"); t != "" {
			rec.Action = t[strings.LastIndex(t, ".")+1:]
		}
	case "azure":
		rec.Action = azureAction(r.Method, r.URL.Path)
	case "gcp":
		rec.Action, _ = gcpmock.Route(r.Method, r.URL.Path)
	}
	return rec
}

// azureAction names an ARM call by method and resource type
// ("PUT Microsoft.Resources/deployments").
func azureAction(method, path string) string {
	switch {
	case strings.HasPrefix(path, "/login/"):
		return "token"
	case strings.HasPrefix(path, "/prices/"):
		return "retail prices"
	case strings.HasPrefix(path, "/arm/operations/"):
		return "GET operation"
	}
	p := strings.TrimPrefix(path, "/arm")
	i := strings.LastIndex(strings.ToLower(p), "/providers/")
	if i < 0 {
		segs := strings.Split(strings.Trim(p, "/"), "/")
		if len(segs)%2 == 0 && len(segs) > 0 {
			return method + " " + segs[len(segs)-2]
		}
		return method + " " + segs[len(segs)-1]
	}
	segs := strings.Split(strings.Trim(p[i+len("/providers/"):], "/"), "/")
	// namespace/type/name[/subtype/name…]: keep the types.
	out := []string{segs[0]}
	for j := 1; j < len(segs); j += 2 {
		out = append(out, segs[j])
	}
	return method + " " + strings.Join(out, "/")
}

// secretKeys are request fields whose values are never logged.
var secretKeys = map[string]bool{"customdata": true, "adminpassword": true, "client_secret": true, "assertion": true,
	"access_token": true, "private_key": true, "secret_access_key": true, "userdata": true, "password": true}

// secretMarks mark values that carry a bootstrap token, a key or a
// fixture secret wherever they appear.
var secretMarks = []string{"erdn1.", "ERIDIAN_TOKEN_EOF", "PRIVATE KEY", awsmock.Secret, azuremock.Secret}

func redactString(key, s string) any {
	if secretKeys[strings.ToLower(key)] {
		return fmt.Sprintf("[redacted %d bytes]", len(s))
	}
	for _, m := range secretMarks {
		if strings.Contains(s, m) {
			return fmt.Sprintf("[redacted %d bytes]", len(s))
		}
	}
	return s
}

// redact copies v with secret fields and values replaced.
func redact(key string, v any) any {
	if secretKeys[strings.ToLower(key)] {
		b, _ := json.Marshal(v)
		return fmt.Sprintf("[redacted %d bytes]", len(b))
	}
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = redact(k, e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = redact("", e)
		}
		return out
	case string:
		return redactString(key, x)
	}
	return v
}
