package v1

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Schema identifiers for v1 documents.
const (
	SchemaNode      = "eridian.node/v1"
	SchemaInventory = "eridian.inventory/v1"
	SchemaRevision  = "eridian.revision/v1"
	SchemaEvent     = "eridian.event/v1"
	SchemaError     = "eridian.error/v1"
	SchemaVersion   = "eridian.version/v1"
	SchemaHealth    = "eridian.health/v1"

	SchemaUser        = "eridian.user/v1"
	SchemaSession     = "eridian.session/v1"
	SchemaSetupStatus = "eridian.setup_status/v1"
	SchemaOwnerSetup  = "eridian.owner_setup/v1"
	SchemaLogin       = "eridian.login/v1"

	SchemaInvitation        = "eridian.invitation/v1"
	SchemaInvitationRequest = "eridian.invitation_request/v1"
	SchemaEnrollRequest     = "eridian.enroll_request/v1"
	SchemaEnrollment        = "eridian.enrollment/v1"
	SchemaCertRequest       = "eridian.cert_request/v1"
	SchemaNodeApproval      = "eridian.node_approval/v1"

	SchemaHeartbeat       = "eridian.heartbeat/v1"
	SchemaControl         = "eridian.control/v1"
	SchemaClusterSnapshot = "eridian.cluster_snapshot/v1"
	SchemaSite            = "eridian.site/v1"
	SchemaGroup           = "eridian.group/v1"
	SchemaSiteRequest     = "eridian.site_request/v1"
	SchemaGroupRequest    = "eridian.group_request/v1"
	SchemaNodeAssignment  = "eridian.node_assignment/v1"
	SchemaNodeMaintenance = "eridian.node_maintenance/v1"
	SchemaNodeDelivery    = "eridian.node_delivery/v1"
	SchemaNodeRename      = "eridian.node_rename/v1"
	SchemaNodeHealth      = "eridian.node_health/v1"

	SchemaRemoteTarget            = "eridian.remote_target/v1"
	SchemaRemoteEnrollment        = "eridian.remote_enrollment/v1"
	SchemaRemoteEnrollmentRequest = "eridian.remote_enrollment_request/v1"
	SchemaAgentEnrollRequest      = "eridian.agent_enroll_request/v1"

	SchemaShare                 = "eridian.share/v1"
	SchemaShareRequest          = "eridian.share_request/v1"
	SchemaSharePause            = "eridian.share_pause/v1"
	SchemaShareMember           = "eridian.share_member/v1"
	SchemaShareMemberRequest    = "eridian.share_member_request/v1"
	SchemaShareAssignment       = "eridian.share_assignment/v1"
	SchemaShareAssignmentResult = "eridian.share_assignment_result/v1"

	SchemaFileManifest = "eridian.file_manifest/v1"

	SchemaService           = "eridian.service/v1"
	SchemaServiceRequest    = "eridian.service_request/v1"
	SchemaServiceResolution = "eridian.service_resolution/v1"

	SchemaZoneRoute        = "eridian.zone_route/v1"
	SchemaZoneRouteRequest = "eridian.zone_route_request/v1"
	SchemaEdgeStatus       = "eridian.edge_status/v1"

	SchemaRouteTrace       = "eridian.route_trace/v1"
	SchemaRouteTestRequest = "eridian.route_test_request/v1"
	SchemaRouteTest        = "eridian.route_test/v1"

	SchemaCustomer           = "eridian.customer/v1"
	SchemaCustomerRequest    = "eridian.customer_request/v1"
	SchemaCustomerSuspension = "eridian.customer_suspension/v1"
	SchemaCustomerUsage      = "eridian.customer_usage/v1"
	SchemaCluster            = "eridian.cluster/v1"
	SchemaClusterRequest     = "eridian.cluster_request/v1"
	SchemaSetupWizard        = "eridian.setup_wizard/v1"
	SchemaSetupJoinRequest   = "eridian.setup_join_request/v1"
	SchemaSetupJoin          = "eridian.setup_join/v1"
	SchemaSetupShareRequest  = "eridian.setup_share_request/v1"
	SchemaSetupComplete      = "eridian.setup_complete/v1"

	SchemaTeamInvitation        = "eridian.team_invitation/v1"
	SchemaTeamInvitationRequest = "eridian.team_invitation_request/v1"
	SchemaTeamInvitationToken   = "eridian.team_invitation_token/v1"
	SchemaTeamInvitationAccept  = "eridian.team_invitation_accept/v1"
	SchemaUserUpdate            = "eridian.user_update/v1"
	SchemaProfileUpdate         = "eridian.profile_update/v1"
	SchemaPasswordChange        = "eridian.password_change/v1"
	SchemaMFAChallenge          = "eridian.mfa_challenge/v1"
	SchemaMFASetup              = "eridian.mfa_setup/v1"
	SchemaMFACode               = "eridian.mfa_code/v1"
	SchemaMFAStatus             = "eridian.mfa_status/v1"
	SchemaRecoveryCodes         = "eridian.recovery_codes/v1"
	SchemaSessionInfo           = "eridian.session_info/v1"
	SchemaSessionRevocation     = "eridian.session_revocation/v1"
	SchemaEffectivePermissions  = "eridian.effective_permissions/v1"

	SchemaAPICredential        = "eridian.api_credential/v1"
	SchemaAPICredentialRequest = "eridian.api_credential_request/v1"
	SchemaAPICredentialRotate  = "eridian.api_credential_rotate/v1"
	SchemaAPICredentialSecret  = "eridian.api_credential_secret/v1"
	SchemaCredentialIdentity   = "eridian.credential_identity/v1"

	SchemaOAuthAuthorizationRequest  = "eridian.oauth_authorization_request/v1"
	SchemaOAuthAuthorizationPrompt   = "eridian.oauth_authorization_prompt/v1"
	SchemaOAuthAuthorizationDecision = "eridian.oauth_authorization_decision/v1"
	SchemaOAuthAuthorizationResult   = "eridian.oauth_authorization_result/v1"
	SchemaMCPGrant                   = "eridian.mcp_grant/v1"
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
	SchemaNodeDelivery, SchemaNodeRename, SchemaNodeHealth,
	SchemaRemoteTarget, SchemaRemoteEnrollment, SchemaRemoteEnrollmentRequest, SchemaAgentEnrollRequest,
	SchemaShare, SchemaShareRequest, SchemaSharePause, SchemaShareMember, SchemaShareMemberRequest,
	SchemaShareAssignment, SchemaShareAssignmentResult, SchemaFileManifest,
	SchemaService, SchemaServiceRequest, SchemaServiceResolution,
	SchemaCluster, SchemaClusterRequest, SchemaSetupWizard, SchemaSetupJoinRequest, SchemaSetupJoin,
	SchemaSetupShareRequest, SchemaSetupComplete,
	SchemaCustomer, SchemaCustomerRequest, SchemaCustomerSuspension, SchemaCustomerUsage,
	SchemaFleetNode, SchemaFleetPage, SchemaFleetAction, SchemaFleetActionResult, SchemaNodeServicePlacement,
	SchemaSharePlacement, SchemaPlacementPlanRequest, SchemaPlacementWhatIfRequest, SchemaPlacementWhatIf,
	SchemaShareConflicts, SchemaShareVersions, SchemaShareAction, SchemaShareActionRequest, SchemaShareActionList,
	SchemaTeamInvitation, SchemaTeamInvitationRequest, SchemaTeamInvitationToken, SchemaTeamInvitationAccept,
	SchemaCachePurgeRequest, SchemaCachePurge, SchemaServiceCache,
	SchemaCacheAnnounce, SchemaCacheAnnounceResult, SchemaCacheShareMeta,
	SchemaMFACode, SchemaMFAStatus, SchemaRecoveryCodes, SchemaSessionInfo, SchemaSessionRevocation,
	SchemaZoneRoute, SchemaZoneRouteRequest, SchemaEdgeStatus,
	SchemaCachePurgeRequest, SchemaCachePurge, SchemaServiceCache,
	SchemaZoneRoute, SchemaZoneRouteRequest, SchemaEdgeStatus,
	SchemaCertificate, SchemaCertificateRequest,
	SchemaCloudProvider, SchemaCloudAccount, SchemaCloudAccountRequest, SchemaCloudCatalog,
	SchemaCloudProvisionRequest, SchemaCloudEstimate, SchemaCloudProvision, SchemaCloudServer,
	SchemaCloudRegionList, SchemaCloudRegionCatalog, SchemaCloudImage, SchemaCloudSettings, SchemaCloudAccountSettings,
	SchemaStoredCredential, SchemaStoredCredentialRequest, SchemaStoredCredentialRotation, SchemaStoredCredentialTest, SchemaCredentialCheck,
	SchemaCredentialOptions, SchemaCredentialOptionsUpdate,
	SchemaNodeTelemetry, SchemaFleetTelemetry, SchemaLinkHealthPage, SchemaLinkTelemetry,
	SchemaServiceDraft, SchemaServiceDraftRequest, SchemaServicePreview, SchemaServiceRollout,
	SchemaRolloutRequest, SchemaServiceDrift, SchemaRolloutPlan,
	SchemaNodeTelemetry, SchemaFleetTelemetry, SchemaLinkHealthPage, SchemaLinkTelemetry,
	SchemaTransportSettings, SchemaTransport, SchemaTransportValidation, SchemaTransportRollback,
	SchemaJob, SchemaJobPage, SchemaAutomationRule, SchemaAutomationRuleRequest, SchemaAutomationDryRun,
	SchemaAutomationApproval, SchemaApprovalDecision, SchemaOpsSettings, SchemaAlert, SchemaAlertPage,
	SchemaNotification, SchemaNotificationInbox, SchemaNotificationRead, SchemaAlertPreferences,
	SchemaNodeAction, SchemaNodeActionList,
	SchemaAgentSettings, SchemaGroupAgentSettings, SchemaNodeAgentSettings, SchemaAgentSettingsList, SchemaAgentSettingsValidation,
	SchemaLinkPolicy, SchemaLinkPolicyRequest, SchemaLinkPolicyPage,
	SchemaAPICredential, SchemaAPICredentialRequest, SchemaAPICredentialRotate, SchemaAPICredentialSecret, SchemaCredentialIdentity,
	SchemaMCPGrant,
	SchemaGeoIPStatus, SchemaGeoIPRefresh,
	SchemaMCPGrant,
	// DNS editor and nameservers (contract v48, dns.go).
	SchemaDNSDomain, SchemaDNSDomainRequest, SchemaDNSRecordList, SchemaDNSChangeSet, SchemaDNSChangePreview,
	SchemaDNSChangeResult, SchemaDNSHistoryEntry, SchemaDNSImportRequest, SchemaDNSDelegation,
	SchemaDNSDomainStatus, SchemaDNSNameserverList, SchemaNameserverZone,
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
