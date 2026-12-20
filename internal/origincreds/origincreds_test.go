package origincreds

import (
	"encoding/json"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

func TestPrepare(t *testing.T) {
	b, err := Prepare(json.RawMessage(`{"access_key_id":" AK ","secret_access_key":"sk"}`))
	if err != nil {
		t.Fatal(err)
	}
	var k apiv1.OriginKeys
	if json.Unmarshal(b, &k) != nil || k.AccessKeyID != "AK" || k.SecretAccessKey != "sk" {
		t.Fatalf("%s", b)
	}
	for _, bad := range []string{`{"access_key_id":"AK"}`, `{"secret_access_key":"sk"}`, `{"access_key_id":"AK","secret_access_key":"sk","region":"x"}`, `[]`} {
		_, err := Prepare(json.RawMessage(bad))
		if err == nil {
			t.Errorf("%s accepted", bad)
		} else if strings.Contains(err.Error(), "sk\"") {
			t.Errorf("error echoes a value: %v", err)
		}
	}
}
