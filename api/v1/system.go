package v1

// VersionInfo is returned by GET /api/v1/version and `meridian version --json`.
type VersionInfo struct {
	Schema     string   `json:"schema"`
	Version    string   `json:"version"`
	Commit     string   `json:"commit"`
	BuildDate  string   `json:"build_date"`
	GoVersion  string   `json:"go_version"`
	Platform   Platform `json:"platform"`
	APIVersion string   `json:"api_version"`
	Schemas    []string `json:"schemas"`
}

// HealthStatus values.
const (
	HealthOK       = "ok"       // serving
	HealthStarting = "starting" // not yet ready
	HealthStopping = "stopping" // shutdown in progress, drain traffic
)

// Health is returned by GET /healthz on every role listener.
type Health struct {
	Schema  string `json:"schema"`
	Status  string `json:"status"`
	Role    Role   `json:"role"`
	Version string `json:"version"`
}

// Page is the envelope for list endpoints. NextCursor is opaque and empty on
// the last page.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}
