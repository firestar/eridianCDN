package remote

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	apiv1 "eridian/api/v1"
	"eridian/internal/enroll"
)

// fakeWinRM is an in-process WinRM HTTPS endpoint emulating a Windows
// host: shells, commands, stdin streaming and output, with the PowerShell
// steps the winrm driver sends implemented over an in-memory filesystem.
type fakeWinRM struct {
	t       *testing.T
	srv     *httptest.Server
	addr    string
	pin     string
	user    string
	pass    string
	reach   *fakeReach
	caPin   string
	control string // CONTROL_LISTEN the MSI was given
	nodeDir string

	mu       sync.Mutex
	requests int
	badAuth  int
	shells   map[string]bool
	cmds     map[string]*fakeCmd
	files    map[string][]byte
	dirs     map[string]bool
	removed  []string
	scripts  []string
	enrolled string
}

type fakeCmd struct {
	script string
	stdin  []byte
	done   bool
}

func newFakeWinRM(t *testing.T, f *fixture) *fakeWinRM {
	t.Helper()
	w := &fakeWinRM{
		t: t, user: "Administrator", pass: "correct horse battery", reach: f.reach, caPin: f.caPin, nodeDir: filepath.Join(f.dir, "win-node"),
		shells: map[string]bool{}, cmds: map[string]*fakeCmd{}, files: map[string][]byte{}, dirs: map[string]bool{},
	}
	w.srv = httptest.NewTLSServer(http.HandlerFunc(w.serve))
	t.Cleanup(w.srv.Close)
	w.addr = strings.TrimPrefix(w.srv.URL, "https://")
	w.pin = certPin(w.srv.TLS.Certificates[0].Certificate[0])
	return w
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func decodePS(t *testing.T, cmdline string) string {
	const flag = "-EncodedCommand "
	i := strings.Index(cmdline, flag)
	if i < 0 {
		t.Errorf("command is not an encoded PowerShell command: %s", cmdline)
		return ""
	}
	b, err := base64.StdEncoding.DecodeString(cmdline[i+len(flag):])
	if err != nil || len(b)%2 != 0 {
		t.Errorf("bad encoded command")
		return ""
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
	}
	return string(utf16.Decode(u))
}

func (w *fakeWinRM) reply(rw http.ResponseWriter, body string) {
	rw.Header().Set("Content-Type", "application/soap+xml;charset=UTF-8")
	fmt.Fprintf(rw, `<s:Envelope xmlns:s="%s" xmlns:rsp="%s" xmlns:w="%s"><s:Header/><s:Body>%s</s:Body></s:Envelope>`, nsSoap, nsShell, nsWsman, body)
}

func (w *fakeWinRM) serve(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	w.requests++
	w.mu.Unlock()
	if u, p, ok := r.BasicAuth(); !ok || u != w.user || p != w.pass {
		w.mu.Lock()
		w.badAuth++
		w.mu.Unlock()
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	data, _ := io.ReadAll(r.Body)
	var root wsNode
	if err := xml.Unmarshal(data, &root); err != nil {
		w.t.Errorf("bad envelope: %v", err)
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	action := strings.TrimSpace(root.find("Action").Text)
	shell := ""
	if sel := root.find("Selector"); sel != nil {
		shell = strings.TrimSpace(sel.Text)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch action {
	case actCreate:
		id := strings.ToUpper(randHex(8))
		w.shells[id] = true
		w.reply(rw, `<rsp:Shell><rsp:ShellId>`+id+`</rsp:ShellId></rsp:Shell>`)
	case actDelete:
		delete(w.shells, shell)
		w.reply(rw, "")
	case actCommand:
		if !w.shells[shell] {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		id := strings.ToUpper(randHex(8))
		w.cmds[id] = &fakeCmd{script: decodePS(w.t, strings.TrimSpace(root.find("Command").Text))}
		w.reply(rw, `<rsp:CommandResponse><rsp:CommandId>`+id+`</rsp:CommandId></rsp:CommandResponse>`)
	case actSend:
		st := root.find("Stream")
		c := w.cmds[st.attr("CommandId")]
		b, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(st.Text))
		c.stdin = append(c.stdin, b...)
		w.reply(rw, `<rsp:SendResponse/>`)
	case actReceive:
		id := root.find("DesiredStream").attr("CommandId")
		c := w.cmds[id]
		out, errOut, code := w.run(r.Context(), c)
		c.done = true
		enc := func(name, s string) string {
			if s == "" {
				return ""
			}
			return `<rsp:Stream Name="` + name + `" CommandId="` + id + `">` + base64.StdEncoding.EncodeToString([]byte(s)) + `</rsp:Stream>`
		}
		w.reply(rw, `<rsp:ReceiveResponse>`+enc("stdout", out)+enc("stderr", errOut)+
			`<rsp:CommandState CommandId="`+id+`" State="`+stateDone+`"><rsp:ExitCode>`+fmt.Sprint(code)+`</rsp:ExitCode></rsp:CommandState></rsp:ReceiveResponse>`)
	case actSignal:
		w.reply(rw, `<rsp:SignalResponse/>`)
	default:
		rw.WriteHeader(http.StatusBadRequest)
	}
}

var (
	psOpenRe    = regexp.MustCompile(`\[IO\.File\]::Open\('((?:[^']|'')*)'`)
	psLiteralRe = regexp.MustCompile(`-LiteralPath '((?:[^']|'')*)'`)
	psControlRe = regexp.MustCompile(`'CONTROL_LISTEN=((?:[^']|'')*)'`)
	psCARe      = regexp.MustCompile(`'CONTROLLER_CA=((?:[^']|'')*)'`)
	psMsiRe     = regexp.MustCompile(`'/i', '"((?:[^']|'')*)"'`)
)

func psUnq(s string) string { return strings.ReplaceAll(s, "''", "'") }

// run executes a command under w.mu.
func (w *fakeWinRM) run(ctx context.Context, c *fakeCmd) (string, string, int) {
	sc := c.script
	switch {
	case strings.Contains(sc, "# eridian:arch"):
		return "AMD64", "", 0
	case strings.Contains(sc, "# eridian:mktemp"):
		d := `C:\Users\Administrator\AppData\Local\Temp\eridian-enroll-` + randHex(16)
		w.dirs[d] = true
		return d, "", 0
	case strings.Contains(sc, "# eridian:write"):
		path := psUnq(psOpenRe.FindStringSubmatch(sc)[1])
		var data []byte
		for _, l := range strings.Split(string(c.stdin), "\n") {
			if l == "" {
				continue
			}
			b, err := base64.StdEncoding.DecodeString(l)
			if err != nil {
				return "", "bad base64", 1
			}
			data = append(data, b...)
		}
		if !w.dirs[path[:strings.LastIndex(path, `\`)]] {
			return "", "no such directory", 1
		}
		w.files[path] = data
		return "", "", 0
	case strings.Contains(sc, "# eridian:sha256"):
		data, ok := w.files[psUnq(psLiteralRe.FindStringSubmatch(sc)[1])]
		if !ok {
			return "", "not found", 1
		}
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:]), "", 0
	case strings.Contains(sc, "# eridian:cleanup"):
		dir := psUnq(psLiteralRe.FindStringSubmatch(sc)[1])
		delete(w.dirs, dir)
		for p := range w.files {
			if strings.HasPrefix(p, dir+`\`) {
				delete(w.files, p)
			}
		}
		w.removed = append(w.removed, dir)
		return "", "", 0
	case strings.Contains(sc, "# eridian:install-windows"):
		w.scripts = append(w.scripts, sc)
		msi := psUnq(psMsiRe.FindStringSubmatch(sc)[1])
		if _, ok := w.files[msi]; !ok {
			return "", "msiexec failed with 1619", exitInstallFailed
		}
		if strings.Contains(sc, "CONTROLLER_URL") || strings.Contains(sc, "token") {
			return "", "the install must not carry a controller URL or token", 2
		}
		control := psUnq(psControlRe.FindStringSubmatch(sc)[1])
		ca := psUnq(psCARe.FindStringSubmatch(sc)[1])
		w.control = control
		if ca != w.caPin {
			return "", "wrong controller CA " + ca, exitEnrollFailed
		}
		cl := enroll.NewClient(w.nodeDir, "", nil)
		fp, err := cl.EnsureKey()
		if err != nil {
			return "", err.Error(), exitEnrollFailed
		}
		host, _, _ := net.SplitHostPort(w.addr)
		_, port, _ := net.SplitHostPort(control)
		w.reach.listen(net.JoinHostPort(host, port), w.nodeDir, nodeInfo("win-host", apiv1.Platform{OS: "windows", Arch: "amd64"}))
		w.enrolled = fp
		return "Node key fingerprint: " + fp + "\r\n", "", 0
	}
	return "", "unknown script", 1
}
