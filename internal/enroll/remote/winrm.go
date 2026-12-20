package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
)

// WinRM (WS-Management) client for the remote shell protocol, HTTPS only.
// The server certificate is pinned by its SHA-256 (target host_key); Basic
// credentials are sent only over a connection whose certificate matched.
// The target's WinRM HTTPS listener must allow Basic authentication for a
// local administrator account.

const (
	nsSoap  = "http://www.w3.org/2003/05/soap-envelope"
	nsAddr  = "http://schemas.xmlsoap.org/ws/2004/08/addressing"
	nsWsman = "http://schemas.dmtf.org/wbem/wsman/1/wsman.xsd"
	nsShell = "http://schemas.microsoft.com/wbem/wsman/1/windows/shell"

	resCmd = "http://schemas.microsoft.com/wbem/wsman/1/windows/shell/cmd"

	actCreate  = "http://schemas.xmlsoap.org/ws/2004/09/transfer/Create"
	actDelete  = "http://schemas.xmlsoap.org/ws/2004/09/transfer/Delete"
	actCommand = "http://schemas.microsoft.com/wbem/wsman/1/windows/shell/Command"
	actSend    = "http://schemas.microsoft.com/wbem/wsman/1/windows/shell/Send"
	actReceive = "http://schemas.microsoft.com/wbem/wsman/1/windows/shell/Receive"
	actSignal  = "http://schemas.microsoft.com/wbem/wsman/1/windows/shell/Signal"

	stateDone       = "http://schemas.microsoft.com/wbem/wsman/1/windows/shell/CommandState/Done"
	signalTerminate = "http://schemas.microsoft.com/wbem/wsman/1/windows/shell/signal/terminate"

	// faultTimedOut is the WSManFault code for an operation timeout with no
	// output yet; Receive is simply repeated.
	faultTimedOut = "2150858793"

	winrmEnvelope = 153600
	winrmChunk    = 32 << 10 // raw stdin bytes per Send
)

type winrmClient struct {
	url        string
	user, pass string
	hc         *http.Client
}

// certPin returns "sha256:<hex>" of a certificate's DER encoding.
func certPin(der []byte) string {
	s := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(s[:])
}

func newWinRM(addr, pin, user, pass string, seen func(string)) *winrmClient {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12, // Windows Server 2016/2019 WinRM has no TLS 1.3
		// The certificate is checked against the pin, not a CA: WinRM
		// listeners usually carry self-signed certificates.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("server sent no certificate")
			}
			got := certPin(cs.PeerCertificates[0].Raw)
			seen(got)
			if got != pin {
				return &hostKeyMismatch{got: got}
			}
			return nil
		},
	}
	tr := &http.Transport{
		TLSClientConfig: tlsCfg, TLSHandshakeTimeout: 20 * time.Second, MaxIdleConns: 2, IdleConnTimeout: 30 * time.Second,
		DialContext: (&net.Dialer{Timeout: 20 * time.Second}).DialContext,
	}
	return &winrmClient{url: "https://" + addr + "/wsman", user: user, pass: pass, hc: &http.Client{Transport: tr, Timeout: 2 * time.Minute}}
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func messageID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("uuid:%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (c *winrmClient) envelope(action, shellID, options, body string) []byte {
	var b strings.Builder
	b.WriteString(`<s:Envelope xmlns:s="` + nsSoap + `" xmlns:a="` + nsAddr + `" xmlns:w="` + nsWsman + `" xmlns:rsp="` + nsShell + `"><s:Header>`)
	b.WriteString(`<a:To>` + xmlEscape(c.url) + `</a:To>`)
	b.WriteString(`<a:ReplyTo><a:Address s:mustUnderstand="true">http://schemas.xmlsoap.org/ws/2004/08/addressing/role/anonymous</a:Address></a:ReplyTo>`)
	b.WriteString(`<w:ResourceURI s:mustUnderstand="true">` + resCmd + `</w:ResourceURI>`)
	b.WriteString(`<a:Action s:mustUnderstand="true">` + action + `</a:Action>`)
	b.WriteString(`<w:MaxEnvelopeSize s:mustUnderstand="true">` + strconv.Itoa(winrmEnvelope) + `</w:MaxEnvelopeSize>`)
	b.WriteString(`<a:MessageID>` + messageID() + `</a:MessageID>`)
	b.WriteString(`<w:Locale xml:lang="en-US" s:mustUnderstand="false"/><w:OperationTimeout>PT20S</w:OperationTimeout>`)
	if shellID != "" {
		b.WriteString(`<w:SelectorSet><w:Selector Name="ShellId">` + xmlEscape(shellID) + `</w:Selector></w:SelectorSet>`)
	}
	if options != "" {
		b.WriteString(`<w:OptionSet>` + options + `</w:OptionSet>`)
	}
	b.WriteString(`</s:Header><s:Body>` + body + `</s:Body></s:Envelope>`)
	return []byte(b.String())
}

// wsNode is a generic XML element tree for responses.
type wsNode struct {
	XMLName xml.Name
	Attrs   []xml.Attr `xml:",any,attr"`
	Text    string     `xml:",chardata"`
	Nodes   []wsNode   `xml:",any"`
}

func (n *wsNode) attr(local string) string {
	for _, a := range n.Attrs {
		if a.Name.Local == local {
			return a.Value
		}
	}
	return ""
}

func (n *wsNode) walk(fn func(*wsNode)) {
	fn(n)
	for i := range n.Nodes {
		n.Nodes[i].walk(fn)
	}
}

func (n *wsNode) find(local string) *wsNode {
	var out *wsNode
	n.walk(func(x *wsNode) {
		if out == nil && x.XMLName.Local == local {
			out = x
		}
	})
	return out
}

type winrmFault struct{ code, reason string }

func (f *winrmFault) Error() string { return "WinRM fault " + f.code + ": " + f.reason }

func (c *winrmClient) call(ctx context.Context, env []byte) (*wsNode, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(env))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/soap+xml;charset=UTF-8")
	req.SetBasicAuth(c.user, c.pass)
	resp, err := c.hc.Do(req)
	if err != nil {
		var hk *hostKeyMismatch
		if errors.As(err, &hk) {
			return nil, mismatchError(hk.got)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "WinRM unreachable")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "read WinRM response")
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, permanent(apiv1.Errorf(apiv1.CodePermissionDenied, "WinRM authentication as %s failed (Basic over HTTPS must be enabled)", c.user))
	}
	var root wsNode
	if err := xml.Unmarshal(data, &root); err != nil {
		return nil, apiv1.Errorf(apiv1.CodeUnavailable, "WinRM answered HTTP %d with an unreadable body", resp.StatusCode)
	}
	if f := root.find("Fault"); f != nil {
		fault := &winrmFault{}
		if wf := f.find("WSManFault"); wf != nil {
			fault.code = wf.attr("Code")
		}
		if t := f.find("Text"); t != nil {
			fault.reason = strings.TrimSpace(t.Text)
		} else if m := f.find("Message"); m != nil {
			fault.reason = strings.TrimSpace(m.Text)
		}
		return &root, fault
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiv1.Errorf(apiv1.CodeUnavailable, "WinRM answered HTTP %d", resp.StatusCode)
	}
	return &root, nil
}

func (c *winrmClient) createShell(ctx context.Context) (string, error) {
	opts := `<w:Option Name="WINRS_NOPROFILE">TRUE</w:Option><w:Option Name="WINRS_CODEPAGE">65001</w:Option>`
	body := `<rsp:Shell><rsp:InputStreams>stdin</rsp:InputStreams><rsp:OutputStreams>stdout stderr</rsp:OutputStreams></rsp:Shell>`
	root, err := c.call(ctx, c.envelope(actCreate, "", opts, body))
	if err != nil {
		return "", wrapFault(err)
	}
	id := ""
	root.walk(func(n *wsNode) {
		if id == "" && (n.XMLName.Local == "ShellId" || n.XMLName.Local == "Selector" && n.attr("Name") == "ShellId") {
			id = strings.TrimSpace(n.Text)
		}
	})
	if id == "" {
		return "", apiv1.NewError(apiv1.CodeUnavailable, "WinRM did not return a shell")
	}
	return id, nil
}

func (c *winrmClient) deleteShell(ctx context.Context, shell string) {
	_, _ = c.call(ctx, c.envelope(actDelete, shell, "", ""))
}

func wrapFault(err error) error {
	var f *winrmFault
	if errors.As(err, &f) {
		return apiv1.Errorf(apiv1.CodeUnavailable, "WinRM fault %s: %s", f.code, f.reason)
	}
	return err
}

// exec runs cmdline in shell, streaming stdin (as base64 lines, see
// winWrite) and collecting bounded stdout/stderr until the command is done.
func (c *winrmClient) exec(ctx context.Context, shell, cmdline string, stdin io.Reader) (string, string, int, error) {
	body := `<rsp:CommandLine><rsp:Command>` + xmlEscape(cmdline) + `</rsp:Command></rsp:CommandLine>`
	opts := `<w:Option Name="WINRS_CONSOLEMODE_STDIN">TRUE</w:Option>`
	root, err := c.call(ctx, c.envelope(actCommand, shell, opts, body))
	if err != nil {
		return "", "", -1, wrapFault(err)
	}
	cid := ""
	if n := root.find("CommandId"); n != nil {
		cid = strings.TrimSpace(n.Text)
	}
	if cid == "" {
		return "", "", -1, apiv1.NewError(apiv1.CodeUnavailable, "WinRM did not return a command id")
	}
	terminate := func() {
		tctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = c.call(tctx, c.envelope(actSignal, shell, "", `<rsp:Signal CommandId="`+xmlEscape(cid)+`"><rsp:Code>`+signalTerminate+`</rsp:Code></rsp:Signal>`))
	}
	send := func(payload []byte, end bool) error {
		attr := ""
		if end {
			attr = ` End="true"`
		}
		_, err := c.call(ctx, c.envelope(actSend, shell, "",
			`<rsp:Send><rsp:Stream Name="stdin" CommandId="`+xmlEscape(cid)+`"`+attr+`>`+base64.StdEncoding.EncodeToString(payload)+`</rsp:Stream></rsp:Send>`))
		return wrapFault(err)
	}
	if stdin != nil {
		buf := make([]byte, winrmChunk)
		for {
			n, rerr := io.ReadFull(stdin, buf)
			if n > 0 {
				line := base64.StdEncoding.EncodeToString(buf[:n]) + "\n"
				if err := send([]byte(line), false); err != nil {
					terminate()
					return "", "", -1, err
				}
			}
			if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				break
			}
			if rerr != nil {
				terminate()
				return "", "", -1, apiv1.Wrap(apiv1.CodeUnavailable, rerr, "read upload")
			}
		}
	}
	if err := send(nil, true); err != nil {
		terminate()
		return "", "", -1, err
	}
	stdout, stderr := &capBuffer{max: 64 << 10}, &capBuffer{max: 16 << 10}
	for {
		if ctx.Err() != nil {
			terminate()
			return stdout.String(), stderr.String(), -1, ctx.Err()
		}
		root, err := c.call(ctx, c.envelope(actReceive, shell, "",
			`<rsp:Receive><rsp:DesiredStream CommandId="`+xmlEscape(cid)+`">stdout stderr</rsp:DesiredStream></rsp:Receive>`))
		var f *winrmFault
		if errors.As(err, &f) && f.code == faultTimedOut {
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				terminate()
				return stdout.String(), stderr.String(), -1, ctx.Err()
			}
			return stdout.String(), stderr.String(), -1, wrapFault(err)
		}
		done, code := false, 0
		root.walk(func(n *wsNode) {
			switch n.XMLName.Local {
			case "Stream":
				if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(n.Text)); err == nil {
					if n.attr("Name") == "stderr" {
						stderr.Write(b)
					} else {
						stdout.Write(b)
					}
				}
			case "CommandState":
				if n.attr("State") == stateDone {
					done = true
					if ec := n.find("ExitCode"); ec != nil {
						code, _ = strconv.Atoi(strings.TrimSpace(ec.Text))
					}
				}
			}
		})
		if done {
			return stdout.String(), stderr.String(), code, nil
		}
	}
}

// winrmDriver installs the signed MSI over WinRM.
type winrmDriver struct{}

const winCleanupTimeout = 30 * time.Second

func (d *winrmDriver) run(ctx context.Context, s *session) (out outcome, err error) {
	if s.Cred == nil || s.Cred.Kind != config.CredWinRMBasic {
		return out, permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, "winrm target needs a winrm_basic credential"))
	}
	pass, err := passwordOr(s.Cred.Password, s.Cred.PasswordFile)
	if err != nil {
		return out, err
	}
	if err := s.Progress(apiv1.RemoteConnecting, "connecting over WinRM to "+s.Target.Address); err != nil {
		return out, err
	}
	pin := apiv1.NormalizeFingerprint(s.Target.HostKey)
	var (
		mu   sync.Mutex
		seen string
	)
	c := newWinRM(s.Target.Address, pin, s.Cred.User, pass, func(fp string) { mu.Lock(); seen = fp; mu.Unlock() })
	defer c.hc.CloseIdleConnections()
	shell, err := c.createShell(ctx)
	if err != nil {
		return out, err
	}
	mu.Lock()
	s.Verified(seen)
	mu.Unlock()
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), winCleanupTimeout)
		defer cancel()
		c.deleteShell(cctx, shell)
	}()

	so, _, code, err := c.exec(ctx, shell, psEncoded(winArch()), nil)
	if err != nil {
		return out, err
	}
	if arch := strings.TrimSpace(so); code != 0 || arch != "AMD64" {
		return out, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "unsupported Windows architecture %q (x64 only)", arch))
	}
	if s.Target.OS != "" && (s.Target.OS != "windows" || s.Target.Arch != "amd64") {
		return out, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "host is windows/amd64, target expects %s/%s", s.Target.OS, s.Target.Arch))
	}
	so, se, code, err := c.exec(ctx, shell, psEncoded(winMktemp()), nil)
	if err != nil {
		return out, err
	}
	dir := strings.TrimSpace(so)
	if code != 0 || !winTmpRe.MatchString(dir) {
		return out, apiv1.Errorf(apiv1.CodeUnavailable, "cannot create a temporary directory on the host: %s", lastLine(se))
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), winCleanupTimeout)
		defer cancel()
		if _, _, code, cerr := c.exec(cctx, shell, psEncoded(winCleanup(dir)), nil); cerr != nil || code != 0 {
			out.Cleanup = "failed"
			s.Log.Warn("could not remove temporary directory on host", "dir", dir, "err", cerr, "exit", code)
		} else {
			out.Cleanup = "done"
		}
	}()

	if err := s.Progress(apiv1.RemoteInstalling, "uploading "+s.Package.Name); err != nil {
		return out, err
	}
	pkgPath := dir + `\` + s.Package.Name
	f, err := os.Open(s.Package.Path)
	if err != nil {
		return out, apiv1.Wrap(apiv1.CodeUnavailable, err, "open package")
	}
	_, se, code, err = c.exec(ctx, shell, psEncoded(winWrite(pkgPath)), f)
	f.Close()
	if err != nil {
		return out, err
	}
	if code != 0 {
		return out, apiv1.Errorf(apiv1.CodeUnavailable, "upload failed: %s", lastLine(se))
	}
	so, _, code, err = c.exec(ctx, shell, psEncoded(winSHA256(pkgPath)), nil)
	if err != nil {
		return out, err
	}
	if code != 0 || "sha256:"+strings.TrimSpace(so) != s.Package.SHA256 {
		return out, apiv1.NewError(apiv1.CodeUnavailable, "uploaded package hash differs from the signed package; not installing")
	}
	if _, se, code, err = c.exec(ctx, shell, psEncoded(winWrite(dir+`\`+tokenFile)), strings.NewReader(s.Token)); err != nil {
		return out, err
	} else if code != 0 {
		return out, apiv1.Errorf(apiv1.CodeUnavailable, "token upload failed: %s", lastLine(se))
	}
	if err := s.Progress(apiv1.RemoteInstalling, "installing "+s.Package.Name+" and enrolling"); err != nil {
		return out, err
	}
	so, se, code, err = c.exec(ctx, shell, psEncoded(winInstall(dir, s.Package.Name, s.CallbackURL, s.Roles, s.Name)), nil)
	if err != nil {
		return out, err
	}
	if code != 0 {
		return out, installError(code, se+"\n"+so)
	}
	out.Fingerprint = reportedFingerprint(so)
	return out, nil
}
