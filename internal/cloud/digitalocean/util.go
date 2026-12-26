package digitalocean

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// jsonDecoder decodes credential data strictly (unknown fields refused,
// like the stored-credential kind).
func jsonDecoder(b []byte) *json.Decoder {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d
}

func strconvItoa(n int) string { return strconv.Itoa(n) }
