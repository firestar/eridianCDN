package enroll

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
)

func endpointClient(t *testing.T, file string, st State) *Client {
	t.Helper()
	c := NewClient(t.TempDir(), file, nil)
	c.loaded, c.state = true, &st
	return c
}

// TestControllerEndpointPush: pushed ports become the preferred URLs on
// the host in use, persist in the identity state, and a transport failure
// moves on to the next candidate (the old URL), then the file's.
func TestControllerEndpointPush(t *testing.T) {
	c := endpointClient(t, "https://ctl.example.net:7404", State{NodeID: "node_x", ControllerURL: "https://ctl.example.net:7404"})
	if got := c.ControllerBase(); got != "https://ctl.example.net:7404" {
		t.Fatalf("base before push %s", got)
	}
	if !c.SetEndpoint(&apiv1.ControllerEndpoint{Ports: []int{7405, 7404}}) {
		t.Fatal("endpoint not applied")
	}
	if c.SetEndpoint(&apiv1.ControllerEndpoint{Ports: []int{7405, 7404}}) {
		t.Fatal("same endpoint applied twice")
	}
	want := []string{"https://ctl.example.net:7405", "https://ctl.example.net:7404"}
	if got := c.ControllerURLs(); !slices.Equal(got, want) || c.ControllerBase() != want[0] {
		t.Fatalf("candidates %v base %s", got, c.ControllerBase())
	}
	b, err := os.ReadFile(c.path(stateFile))
	if err != nil {
		t.Fatal(err)
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil || !slices.Equal(st.ControllerURLs, want) || st.FileURL != "https://ctl.example.net:7404" {
		t.Fatalf("persisted %+v %v", st, err)
	}
	c.ControllerUnreachable("https://ctl.example.net:7404") // not the one in use: no-op
	if c.ControllerBase() != want[0] {
		t.Fatal("stale failure moved the candidate")
	}
	c.ControllerUnreachable(want[0])
	if c.ControllerBase() != want[1] {
		t.Fatalf("after failure %s", c.ControllerBase())
	}
	// After confirmation only the new port is pushed: it is tried first
	// again.
	c.SetEndpoint(&apiv1.ControllerEndpoint{Ports: []int{7405}})
	if got := c.ControllerURLs(); !slices.Equal(got, want) || c.ControllerBase() != want[0] {
		t.Fatalf("after confirm %v base %s", got, c.ControllerBase())
	}
	// Explicit URLs come before ports.
	c.SetEndpoint(&apiv1.ControllerEndpoint{URLs: []string{"https://nodes.example.net/"}, Ports: []int{7405}})
	if got := c.ControllerURLs(); got[0] != "https://nodes.example.net" {
		t.Fatalf("explicit URL %v", got)
	}
}

// TestControllerURLFileEditWins: an operator who edits controller_url
// after a push (break-glass) gets it tried first.
func TestControllerURLFileEditWins(t *testing.T) {
	c := endpointClient(t, "https://rescue.example.net:7404", State{NodeID: "node_x", ControllerURL: "https://ctl.example.net:7404",
		ControllerURLs: []string{"https://ctl.example.net:9999"}, FileURL: "https://ctl.example.net:7404"})
	if got := c.ControllerURLs(); got[0] != "https://rescue.example.net:7404" || !slices.Contains(got, "https://ctl.example.net:9999") {
		t.Fatalf("candidates %v", got)
	}
	// Unchanged file: the pushed URL wins.
	c = endpointClient(t, "https://ctl.example.net:7404", State{NodeID: "node_x", ControllerURL: "https://ctl.example.net:7404",
		ControllerURLs: []string{"https://ctl.example.net:9999"}, FileURL: "https://ctl.example.net:7404"})
	if got := c.ControllerBase(); got != "https://ctl.example.net:9999" {
		t.Fatalf("base %s", got)
	}
}
