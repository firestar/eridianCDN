package v1

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestEmptyAllowListRefused: "allow nobody" must not be stored as "allow
// everybody", in a service or in a draft.
func TestEmptyAllowListRefused(t *testing.T) {
	base, _ := json.Marshal(featureRequest(EdgeFeatures{}))
	for list, field := range map[string]string{`{"allow_ips":[]}`: "access.allow_ips", `{"allow_countries":[]}`: "access.allow_countries",
		`{"allow_ips":[],"deny_ips":["192.0.2.1"]}`: "access.allow_ips", `{"allow_countries":[],"allow_ips":["192.0.2.1"]}`: "access.allow_countries"} {
		body := strings.TrimSuffix(string(base), "}") + `,"access":` + list + "}"
		var e *Error
		if err := Decode([]byte(body), SchemaServiceRequest, &ServiceRequest{}); !errors.As(err, &e) || e.Field != field {
			t.Errorf("service %s: %v", list, err)
		}
		draft := fmt.Sprintf(`{"schema":%q,"spec":%s}`, SchemaServiceDraftRequest, body)
		e = nil
		if err := Decode([]byte(draft), SchemaServiceDraftRequest, &ServiceDraftRequest{}); !errors.As(err, &e) || e.Field != "spec."+field {
			t.Errorf("draft %s: %v", list, err)
		}
	}
	body := strings.TrimSuffix(string(base), "}") + `,"access":{"deny_ips":[],"deny_countries":[]}}`
	if err := Decode([]byte(body), SchemaServiceRequest, &ServiceRequest{}); err != nil {
		t.Errorf("an empty deny list means none: %v", err)
	}
}
