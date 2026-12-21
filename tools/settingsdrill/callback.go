package main

// Card PD6: the private-controller release retires the callback URL
// settings (cloud.callback_url, card PD2; remote.callback_url, card PD4).
// callback-seed runs on 1.0.2, where both were runtime settings, and makes
// sure the stored cluster document holds them; callback-verify runs after
// the upgrade and checks they migrated away cleanly.

import (
	"encoding/json"
	"fmt"

	apiv1 "eridian/api/v1"
)

var retiredCallbackKeys = []string{"cloud.callback_url", "remote.callback_url"}

const seededCallback = `"https://ctl.example.invalid:7404"`

func callbackSeed() error {
	c, err := login()
	if err != nil {
		return err
	}
	var s apiv1.Settings
	c.mustCall("GET", "/api/v1/settings/cluster", nil, 0, &s)
	vals := map[string]json.RawMessage{}
	for k, v := range s.Current.Values {
		vals[k] = v
	}
	changed := false
	for _, k := range retiredCallbackKeys {
		if _, ok := vals[k]; !ok {
			vals[k] = json.RawMessage(seededCallback)
			changed = true
		}
	}
	if changed {
		doc := apiv1.SettingsDocument{Schema: apiv1.SchemaSettingsDocument, Scope: s.Current.Scope, Values: vals, Note: "PD6 drill: callback URLs",
			Reauth: &apiv1.CredentialReauth{Password: password}}
		c.mustCall("PUT", "/api/v1/settings/cluster", doc, s.Current.Revision, &s)
	}
	for _, k := range retiredCallbackKeys {
		if _, ok := s.Current.Values[k]; !ok {
			return fmt.Errorf("1.0.2 did not store %s: %v", k, keys(s.Current.Values))
		}
	}
	ok("1.0.2 cluster settings revision %d store cloud.callback_url=%s and remote.callback_url=%s",
		s.Current.Revision, s.Current.Values["cloud.callback_url"], s.Current.Values["remote.callback_url"])
	return nil
}

func callbackVerify() error {
	c, err := login()
	if err != nil {
		return err
	}
	var s apiv1.Settings
	c.mustCall("GET", "/api/v1/settings/cluster", nil, 0, &s)
	for _, k := range retiredCallbackKeys {
		if _, ok := s.Current.Values[k]; ok {
			return fmt.Errorf("%s still stored after the upgrade", k)
		}
		for _, e := range s.Effective {
			if e.Key == k {
				return fmt.Errorf("%s still effective: %+v", k, e)
			}
		}
		if _, ok := s.Suggested[k]; ok {
			return fmt.Errorf("%s suggested", k)
		}
	}
	if len(s.Current.Values) == 0 {
		return fmt.Errorf("the upgrade lost the other stored settings")
	}
	rev := s.Current.Revision
	vals := map[string]json.RawMessage{}
	for k, v := range s.Current.Values {
		vals[k] = v
	}
	vals["smtp.timeout"] = json.RawMessage(`"51s"`)
	doc := apiv1.SettingsDocument{Schema: apiv1.SchemaSettingsDocument, Scope: s.Current.Scope, Values: vals, Note: "PD6 drill: change after upgrade",
		Reauth: &apiv1.CredentialReauth{Password: password}}
	c.mustCall("PUT", "/api/v1/settings/cluster", doc, s.Current.Revision, &s)
	if string(s.Current.Values["smtp.timeout"]) != `"51s"` {
		return fmt.Errorf("change after upgrade not stored: %s", s.Current.Values["smtp.timeout"])
	}
	// A client that still sends a retired key (an old console tab, a
	// script) is not refused: the key is dropped.
	vals["cloud.callback_url"] = json.RawMessage(seededCallback)
	vals["smtp.timeout"] = json.RawMessage(`"52s"`)
	doc.Values, doc.Note = vals, "PD6 drill: stale client sends a retired key"
	if err := c.call("PUT", "/api/v1/settings/cluster", doc, s.Current.Revision, &s); err != nil {
		return fmt.Errorf("retired key in a PUT refused: %v", err)
	}
	if _, ok := s.Current.Values["cloud.callback_url"]; ok || string(s.Current.Values["smtp.timeout"]) != `"52s"` {
		return fmt.Errorf("stale PUT: retired key stored again or change lost: %s", s.Current.Values["smtp.timeout"])
	}
	var list apiv1.ReachEnrollmentList
	c.mustCall("GET", "/api/v1/reach/enrollments", nil, 0, &list)
	ok("after the upgrade: callback URL settings gone (stored, effective, suggested), %d other stored keys kept (revision %d), changes apply (revision %d), a stale PUT with cloud.callback_url is accepted and dropped; reach enrollments available (CA pin %s)",
		len(s.Current.Values), rev, s.Current.Revision, list.CAPin)
	return nil
}

func keys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
