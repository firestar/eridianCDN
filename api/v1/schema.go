package v1

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Schema identifiers for v1 documents.
const (
	SchemaNode      = "meridian.node/v1"
	SchemaInventory = "meridian.inventory/v1"
	SchemaRevision  = "meridian.revision/v1"
	SchemaEvent     = "meridian.event/v1"
	SchemaError     = "meridian.error/v1"
	SchemaVersion   = "meridian.version/v1"
	SchemaHealth    = "meridian.health/v1"

	SchemaUser        = "meridian.user/v1"
	SchemaSession     = "meridian.session/v1"
	SchemaSetupStatus = "meridian.setup_status/v1"
	SchemaOwnerSetup  = "meridian.owner_setup/v1"
	SchemaLogin       = "meridian.login/v1"

	SchemaInvitation        = "meridian.invitation/v1"
	SchemaInvitationRequest = "meridian.invitation_request/v1"
	SchemaEnrollRequest     = "meridian.enroll_request/v1"
	SchemaEnrollment        = "meridian.enrollment/v1"
	SchemaCertRequest       = "meridian.cert_request/v1"
	SchemaNodeApproval      = "meridian.node_approval/v1"

	SchemaHeartbeat       = "meridian.heartbeat/v1"
	SchemaControl         = "meridian.control/v1"
	SchemaClusterSnapshot = "meridian.cluster_snapshot/v1"
	SchemaSite            = "meridian.site/v1"
	SchemaGroup           = "meridian.group/v1"
	SchemaSiteRequest     = "meridian.site_request/v1"
	SchemaGroupRequest    = "meridian.group_request/v1"
	SchemaNodeAssignment  = "meridian.node_assignment/v1"
	SchemaNodeMaintenance = "meridian.node_maintenance/v1"
	SchemaNodeDelivery    = "meridian.node_delivery/v1"
	SchemaNodeHealth      = "meridian.node_health/v1"

	SchemaRemoteTarget            = "meridian.remote_target/v1"
	SchemaRemoteEnrollment        = "meridian.remote_enrollment/v1"
	SchemaRemoteEnrollmentRequest = "meridian.remote_enrollment_request/v1"
	SchemaAgentEnrollRequest      = "meridian.agent_enroll_request/v1"

	SchemaShare                 = "meridian.share/v1"
	SchemaShareRequest          = "meridian.share_request/v1"
	SchemaSharePause            = "meridian.share_pause/v1"
	SchemaShareMember           = "meridian.share_member/v1"
	SchemaShareMemberRequest    = "meridian.share_member_request/v1"
	SchemaShareAssignment       = "meridian.share_assignment/v1"
	SchemaShareAssignmentResult = "meridian.share_assignment_result/v1"

	SchemaFileManifest = "meridian.file_manifest/v1"

	SchemaService           = "meridian.service/v1"
	SchemaServiceRequest    = "meridian.service_request/v1"
	SchemaServiceResolution = "meridian.service_resolution/v1"

	SchemaZoneRoute        = "meridian.zone_route/v1"
	SchemaZoneRouteRequest = "meridian.zone_route_request/v1"
	SchemaEdgeStatus       = "meridian.edge_status/v1"

	SchemaRouteTrace       = "meridian.route_trace/v1"
	SchemaRouteTestRequest = "meridian.route_test_request/v1"
	SchemaRouteTest        = "meridian.route_test/v1"

	SchemaCustomer           = "meridian.customer/v1"
	SchemaCustomerRequest    = "meridian.customer_request/v1"
	SchemaCustomerSuspension = "meridian.customer_suspension/v1"
	SchemaCustomerUsage      = "meridian.customer_usage/v1"
	SchemaCluster            = "meridian.cluster/v1"
	SchemaClusterRequest     = "meridian.cluster_request/v1"
	SchemaSetupWizard        = "meridian.setup_wizard/v1"
	SchemaSetupJoinRequest   = "meridian.setup_join_request/v1"
	SchemaSetupJoin          = "meridian.setup_join/v1"
	SchemaSetupShareRequest  = "meridian.setup_share_request/v1"
	SchemaSetupComplete      = "meridian.setup_complete/v1"

	SchemaTeamInvitation        = "meridian.team_invitation/v1"
	SchemaTeamInvitationRequest = "meridian.team_invitation_request/v1"
	SchemaTeamInvitationToken   = "meridian.team_invitation_token/v1"
	SchemaTeamInvitationAccept  = "meridian.team_invitation_accept/v1"
	SchemaUserUpdate            = "meridian.user_update/v1"
	SchemaProfileUpdate         = "meridian.profile_update/v1"
	SchemaPasswordChange        = "meridian.password_change/v1"
	SchemaMFAChallenge          = "meridian.mfa_challenge/v1"
	SchemaMFASetup              = "meridian.mfa_setup/v1"
	SchemaMFACode               = "meridian.mfa_code/v1"
	SchemaMFAStatus             = "meridian.mfa_status/v1"
	SchemaRecoveryCodes         = "meridian.recovery_codes/v1"
	SchemaSessionInfo           = "meridian.session_info/v1"
	SchemaSessionRevocation     = "meridian.session_revocation/v1"
	SchemaEffectivePermissions  = "meridian.effective_permissions/v1"
)

// Schemas lists every v1 schema identifier, for version output and docs.
var Schemas = []string{
	SchemaNode, SchemaInventory, SchemaRevision, SchemaEvent,
	SchemaError, SchemaVersion, SchemaHealth,
	SchemaUser, SchemaSession, SchemaSetupStatus, SchemaOwnerSetup, SchemaLogin,
	SchemaInvitation, SchemaInvitationRequest, SchemaEnrollRequest, SchemaEnrollment,
	SchemaCertRequest, SchemaNodeApproval,
	SchemaHeartbeat, SchemaControl, SchemaClusterSnapshot, SchemaSite, SchemaGroup,
	SchemaSiteRequest, SchemaGroupRequest, SchemaNodeAssignment, SchemaNodeMaintenance,
	SchemaNodeDelivery, SchemaNodeHealth,
	SchemaBackupManifest, SchemaRestoreRecord, SchemaUpgradeCheck,
	SchemaRemoteTarget, SchemaRemoteEnrollment, SchemaRemoteEnrollmentRequest, SchemaAgentEnrollRequest,
	SchemaShare, SchemaShareRequest, SchemaSharePause, SchemaShareMember, SchemaShareMemberRequest,
	SchemaShareAssignment, SchemaShareAssignmentResult, SchemaFileManifest,
	SchemaService, SchemaServiceRequest, SchemaServiceResolution,
	SchemaCluster, SchemaClusterRequest, SchemaSetupWizard, SchemaSetupJoinRequest, SchemaSetupJoin,
	SchemaSetupShareRequest, SchemaSetupComplete,
	SchemaCustomer, SchemaCustomerRequest, SchemaCustomerSuspension, SchemaCustomerUsage,
	SchemaFleetNode, SchemaFleetPage, SchemaFleetAction, SchemaFleetActionResult, SchemaNodeServicePlacement,
	SchemaSharePlacement, SchemaPlacementPlanRequest,
	SchemaShareConflicts, SchemaShareVersions, SchemaShareAction, SchemaShareActionRequest, SchemaShareActionList,
	SchemaTeamInvitation, SchemaTeamInvitationRequest, SchemaTeamInvitationToken, SchemaTeamInvitationAccept,
	SchemaUserUpdate, SchemaProfileUpdate, SchemaPasswordChange, SchemaMFAChallenge, SchemaMFASetup,
	SchemaMFACode, SchemaMFAStatus, SchemaRecoveryCodes, SchemaSessionInfo, SchemaSessionRevocation,
	SchemaZoneRoute, SchemaZoneRouteRequest, SchemaEdgeStatus,
	SchemaCachePurgeRequest, SchemaCachePurge, SchemaServiceCache,
	SchemaZoneRoute, SchemaZoneRouteRequest, SchemaEdgeStatus,
	SchemaCertificate, SchemaCertificateRequest,
	SchemaCloudProvider, SchemaCloudAccount, SchemaCloudAccountRequest, SchemaCloudCatalog,
	SchemaCloudProvisionRequest, SchemaCloudEstimate, SchemaCloudProvision, SchemaCloudServer,
	SchemaNodeTelemetry, SchemaFleetTelemetry, SchemaLinkHealthPage, SchemaLinkTelemetry,
	SchemaServiceDraft, SchemaServiceDraftRequest, SchemaServicePreview, SchemaServiceRollout,
	SchemaRolloutRequest, SchemaServiceDrift,
	SchemaNodeTelemetry, SchemaFleetTelemetry, SchemaLinkHealthPage, SchemaLinkTelemetry,
	SchemaTransportSettings, SchemaTransport, SchemaTransportValidation, SchemaTransportRollback,
	SchemaJob, SchemaJobPage, SchemaAutomationRule, SchemaAutomationRuleRequest, SchemaAutomationDryRun,
	SchemaAutomationApproval, SchemaApprovalDecision, SchemaOpsSettings, SchemaAlert, SchemaAlertPage,
	SchemaNotification, SchemaNotificationInbox, SchemaNotificationRead, SchemaAlertPreferences,
	SchemaNodeAction, SchemaNodeActionList,
	SchemaAgentSettings, SchemaGroupAgentSettings, SchemaNodeAgentSettings, SchemaAgentSettingsList, SchemaAgentSettingsValidation,
	SchemaLinkPolicy, SchemaLinkPolicyRequest, SchemaLinkPolicyPage,
}

// Validator is implemented by documents that can check their own invariants.
type Validator interface {
	Validate() error
}

// Decode parses a v1 document, checks its schema identifier against want and
// runs Validate when the target implements Validator. Unknown fields are
// ignored (additive compatibility); a different major version is rejected with
// CodeUnsupportedSchema.
func Decode(data []byte, want string, v any) error {
	var head struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return Errorf(CodeInvalidArgument, "malformed JSON: %v", err)
	}
	if err := CheckSchema(head.Schema, want); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(v); err != nil {
		return Errorf(CodeInvalidArgument, "decode %s: %v", want, err)
	}
	if val, ok := v.(Validator); ok {
		if err := val.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// CheckSchema reports whether got names the same document kind and major
// version as want.
func CheckSchema(got, want string) error {
	if got == want {
		return nil
	}
	if got == "" {
		return NewError(CodeInvalidArgument, "missing schema field").WithField("schema")
	}
	gk, gv, _ := strings.Cut(got, "/")
	wk, _, _ := strings.Cut(want, "/")
	if gk != wk {
		return Errorf(CodeInvalidArgument, "schema %q is not a %q document", got, want).WithField("schema")
	}
	return &Error{
		Code:    CodeUnsupportedSchema,
		Message: fmt.Sprintf("schema version %q is not supported; this build reads %q", gv, want),
		Field:   "schema",
	}
}
