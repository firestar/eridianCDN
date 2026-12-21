package enroll

import (
	"encoding/json"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
)

// Controller URL candidates (card ST5). The controller pushes where its
// node listener is (ClusterSnapshot.controller) before it moves; the node
// stores the pushed URLs in its identity state (they survive restarts)
// and tries, in order: the file's controller_url when an operator changed
// it since (break-glass), the pushed URLs, the file's URL and the URL it
// enrolled with. A transport failure moves on to the next candidate.

func trimURL(u string) string { return strings.TrimSuffix(strings.TrimSpace(u), "/") }

// candidatesLocked lists the controller URLs to try. Callers hold c.mu.
func (c *Client) candidatesLocked() []string {
	var out []string
	add := func(u string) {
		if u = trimURL(u); u != "" && !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	file := trimURL(c.ControllerURL)
	if c.state != nil && c.state.FileURL != "" && file != "" && file != c.state.FileURL {
		add(file) // the operator edited controller_url: it wins
	}
	if c.state != nil {
		for _, u := range c.state.ControllerURLs {
			add(u)
		}
	}
	add(file)
	if c.state != nil {
		add(c.state.ControllerURL)
	}
	return out
}

// baseLocked is the controller URL in use (ReverseBase for a node that
// only has controller-opened connections). Callers hold c.mu.
func (c *Client) baseLocked() string {
	cs := c.candidatesLocked()
	if len(cs) == 0 {
		if c.Reverse != nil {
			return ReverseBase
		}
		return ""
	}
	return cs[c.urlIdx%len(cs)]
}

// ControllerBase is the controller node listener URL in use.
func (c *Client) ControllerBase() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.ensureLoaded()
	return c.baseLocked()
}

// ControllerURLs lists the candidates in order (diagnostics, tests).
func (c *Client) ControllerURLs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.ensureLoaded()
	return c.candidatesLocked()
}

// ControllerUnreachable moves to the next candidate after base failed at
// the transport level (no-op when base is no longer the one in use).
func (c *Client) ControllerUnreachable(base string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cs := c.candidatesLocked()
	if len(cs) < 2 || c.baseLocked() != trimURL(base) {
		return
	}
	c.urlIdx++
	c.closeIdle()
	c.Logger.Warn("controller unreachable; trying the next controller URL", "failed", base, "next", c.baseLocked())
}

// SetEndpoint records the controller's pushed endpoint (card ST5): its
// URLs, then each port on the host in use. It reports whether the
// candidates changed; then the first new one is tried next.
func (c *Client) SetEndpoint(ep *apiv1.ControllerEndpoint) bool {
	if ep == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == nil {
		return false
	}
	var list []string
	add := func(u string) {
		if u = trimURL(u); u != "" && !slices.Contains(list, u) {
			list = append(list, u)
		}
	}
	for _, u := range ep.URLs {
		add(u)
	}
	if len(ep.Ports) > 0 {
		host := ""
		if u, err := url.Parse(c.baseLocked()); err == nil {
			host = u.Hostname()
		}
		if host != "" {
			for _, p := range ep.Ports {
				add("https://" + net.JoinHostPort(host, strconv.Itoa(p)))
			}
		}
	}
	if len(list) == 0 || slices.Equal(list, c.state.ControllerURLs) {
		return false
	}
	prev := slices.Clone(c.state.ControllerURLs)
	c.state.ControllerURLs = list
	if c.state.FileURL == "" {
		c.state.FileURL = trimURL(c.ControllerURL)
	}
	c.urlIdx = 0
	c.closeIdle()
	b, _ := json.MarshalIndent(c.state, "", "  ")
	if err := writeFileAtomic(c.path(stateFile), append(b, '\n'), 0o600); err != nil {
		c.Logger.Warn("could not persist the controller URLs; they apply until restart", "err", err)
	}
	c.Logger.Info("controller endpoint changed", "urls", list, "previous", prev)
	return true
}
