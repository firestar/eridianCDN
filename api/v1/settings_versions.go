package v1

// Stored versions of the node settings records and the ops settings (card
// "ST4 gap: settings rollback"). Like the cluster settings and the peer
// transport, each record keeps its earlier versions (newest first, at most
// MaxVersionHistory) for rollback: a rollback stores an earlier version
// (or the built-in state, revision 0) again as a new revision, conditional
// on the current revision (If-Match).
//
//	GET  /api/v1/settings/node/history                cluster.read  eridian.agent_settings_history/v1
//	POST /api/v1/settings/node/rollback               cluster.edit  If-Match + eridian.version_rollback/v1 -> eridian.node_defaults/v1
//	GET  /api/v1/groups/{id}/agent-settings/history   cluster.read  eridian.agent_settings_history/v1
//	POST /api/v1/groups/{id}/agent-settings/rollback  cluster.edit  If-Match + eridian.version_rollback/v1 -> eridian.group_agent_settings/v1
//	GET  /api/v1/nodes/{id}/agent-settings/history    cluster.read  eridian.agent_settings_history/v1
//	POST /api/v1/nodes/{id}/agent-settings/rollback   cluster.edit  If-Match + eridian.version_rollback/v1 -> eridian.node_agent_settings/v1
//	GET  /api/v1/ops/settings/history                 cluster.read  eridian.ops_settings_history/v1
//	POST /api/v1/ops/settings/rollback                cluster.edit  If-Match + eridian.version_rollback/v1 -> eridian.ops_settings/v1

// Version history schemas.
const (
	SchemaAgentSettingsHistory = "eridian.agent_settings_history/v1"
	SchemaOpsSettingsHistory   = "eridian.ops_settings_history/v1"
	SchemaVersionRollback      = "eridian.version_rollback/v1"
)

// MaxVersionHistory bounds the earlier versions kept per record.
const MaxVersionHistory = 20

// AgentSettingsHistory is one node settings record's earlier versions
// (eridian.agent_settings_history/v1). ID is the group, the node or
// NodeDefaultsID; Revision the current one (0: never written).
type AgentSettingsHistory struct {
	Schema   string          `json:"schema"`
	ID       string          `json:"id"`
	Revision uint64          `json:"revision"`
	Versions []AgentSettings `json:"versions"` // newest first; Revision is each version's
}

// OpsSettingsHistory is the ops settings' earlier versions
// (eridian.ops_settings_history/v1).
type OpsSettingsHistory struct {
	Schema   string        `json:"schema"`
	Revision uint64        `json:"revision"`
	Versions []OpsSettings `json:"versions"` // newest first
}

// VersionRollback stores an earlier version again as a new revision
// (eridian.version_rollback/v1).
type VersionRollback struct {
	Schema   string `json:"schema"`
	Revision uint64 `json:"revision"` // 0: the built-in state (node records: inherit everything; ops: defaults)
	Note     string `json:"note,omitempty"`
}

// Validate checks VersionRollback invariants.
func (r *VersionRollback) Validate() error {
	if err := CheckSchema(r.Schema, SchemaVersionRollback); err != nil {
		return err
	}
	return checkNote(r.Note)
}

func checkNote(note string) error {
	if !validText(note, 256) {
		return NewError(CodeInvalidArgument, "note must be at most 256 printable characters").WithField("note")
	}
	return nil
}

// PushVersion returns history with cur in front, bounded by
// MaxVersionHistory.
func PushVersion[T any](cur T, history []T) []T {
	out := make([]T, 0, min(len(history)+1, MaxVersionHistory))
	out = append(out, cur)
	for _, h := range history {
		if len(out) == MaxVersionHistory {
			break
		}
		out = append(out, h)
	}
	return out
}
