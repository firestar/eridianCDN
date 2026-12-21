package enroll

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"testing"
)

// fakeReverse is a ReverseDialer with settable state.
type fakeReverse struct{ ready, only, nodeDials bool }

func (f *fakeReverse) Take(context.Context, func() string) (net.Conn, error) {
	return nil, errors.New("fake: no connection")
}
func (f *fakeReverse) Ready() bool     { return f.ready }
func (f *fakeReverse) Only() bool      { return f.only }
func (f *fakeReverse) NodeDials() bool { return f.nodeDials }

// TestHybridReverseOnly (card PD1 gap): a hybrid node (control listener
// and controller_url) enrolled over a controller-opened connection never
// dials out until an approved snapshot set node_dials; one enrolled by
// dialing out keeps dialing; an enrollment over the controller's
// connection in progress forces it.
func TestHybridReverseOnly(t *testing.T) {
	const file = "https://ctl.example.net:7404"
	rv := &fakeReverse{}
	c := endpointClient(t, file, State{NodeID: "node_x", ControllerURL: file, ControllerDialed: true})
	c.Reverse = rv
	if !c.ReverseOnly() {
		t.Fatal("controller-dialed hybrid node would dial out before a snapshot decided its mode")
	}
	rv.nodeDials = true
	if c.ReverseOnly() {
		t.Fatal("node_dials snapshot must release the node to dial out")
	}
	rv.nodeDials, rv.only = false, true
	if !c.ReverseOnly() {
		t.Fatal("controller_dials must keep the node off outbound dials")
	}

	out := endpointClient(t, file, State{NodeID: "node_y", ControllerURL: file})
	out.Reverse = &fakeReverse{}
	if out.ReverseOnly() {
		t.Fatal("node enrolled by dialing out must keep dialing while undecided")
	}
	out.reverseHold.Add(1)
	if !out.ReverseOnly() {
		t.Fatal("reach enrollment in progress must use controller-opened connections only")
	}
	out.reverseHold.Add(-1)

	none := endpointClient(t, "", State{NodeID: "node_z"})
	none.Reverse = &fakeReverse{}
	if !none.ReverseOnly() {
		t.Fatal("no controller URL: only controller-opened connections")
	}
}

// TestApplyTransportKeepsProxy (card PD1 gap): a hybrid node keeps
// HTTPS_PROXY for its own dials and bypasses it for controller-opened
// connections; an https:// proxy is dialed as a proxy, not as the
// controller.
func TestApplyTransportKeepsProxy(t *testing.T) {
	const file = "https://ctl.example.net:7404"
	rv := &fakeReverse{}
	c := endpointClient(t, file, State{NodeID: "node_x", ControllerURL: file})
	c.Reverse = rv
	proxy, _ := url.Parse("http://proxy.example.net:3128")
	tr := &http.Transport{Proxy: http.ProxyURL(proxy)}
	c.ApplyTransport(tr)
	if tr.DialTLSContext == nil {
		t.Fatal("DialTLSContext not installed")
	}
	req, _ := http.NewRequest(http.MethodGet, file+"/node/v1/control", nil)
	if got, err := tr.Proxy(req); err != nil || got == nil || got.String() != proxy.String() {
		t.Fatalf("node_dials request proxy = %v, %v; want %s", got, err, proxy)
	}
	rv.ready = true
	if got, err := tr.Proxy(req); err != nil || got != nil {
		t.Fatalf("controller-opened connection request proxy = %v, %v; want none", got, err)
	}
	// node_dials (handover): the node dials through its proxy even while a
	// controller-opened connection waits.
	rv.nodeDials = true
	if got, _ := tr.Proxy(req); got == nil || got.String() != proxy.String() {
		t.Fatalf("node_dials request with a pooled connection: proxy = %v; want %s", got, proxy)
	}
	rv.nodeDials = false
	rv.ready, rv.only = false, true
	if got, _ := tr.Proxy(req); got != nil {
		t.Fatalf("controller_dials request proxy = %v; want none", got)
	}

	// No proxy configured: stays none.
	tr2 := &http.Transport{}
	c.ApplyTransport(tr2)
	if tr2.Proxy != nil {
		t.Fatal("proxy invented")
	}

	// https proxy: remembered so DialTLS dials it with a default TLS
	// config instead of the controller's.
	rv.only = false
	hp, _ := url.Parse("https://secure-proxy.example.net")
	tr3 := &http.Transport{Proxy: http.ProxyURL(hp)}
	c.ApplyTransport(tr3)
	if got, _ := tr3.Proxy(req); got == nil || got.Host != hp.Host {
		t.Fatalf("https proxy = %v", got)
	}
	if _, ok := c.httpsProxies.Load("secure-proxy.example.net:443"); !ok {
		t.Fatal("https proxy address not recorded for DialTLS")
	}
}
