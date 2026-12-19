package cloud

import (
	"context"
	"errors"

	apiv1 "meridian/api/v1"
)

// Credential is the content of a configured credential file, read when a
// provider is called. Adapters parse Data in their own format; it must never
// be logged, stored or put into errors.
type Credential struct {
	Ref  string // credential_ref name
	Data []byte
}

// Access is the result of an access check.
type Access struct {
	// ProviderAccount identifies what the credentials reach (AWS account
	// ID, Azure subscription, GCP project).
	ProviderAccount string
	// Missing lists required permissions the credentials lack. A non-empty
	// list fails the check.
	Missing []string
}

// Bootstrap is what a new instance needs to enroll: adapters render it into
// the instance's first-boot script (user data, custom data, startup
// script), normally with LinuxUserData or WindowsUserData. Token is a
// single-use invitation secret; adapters must pass it only to the instance
// and never log it, tag with it or return it.
type Bootstrap struct {
	CallbackURL string // controller node listener (https)
	Token       string
	NodeName    string
	Roles       []apiv1.Role
	// Packages install Meridian on images that do not include it
	// (controller.cloud.packages); the script picks the one matching the
	// instance's OS, architecture and package manager.
	Packages []Package
}

// Package is a Meridian package an instance may download on first boot.
type Package struct {
	OS     string // linux, windows
	Arch   string // amd64, arm64
	Format string // deb, rpm, msi
	URL    string // https
	SHA256 string // lowercase hex
}

// CreateRequest creates one instance.
type CreateRequest struct {
	// Token is the idempotency token ("<provision id>-<index>"), stable
	// across retries: Create with a token that already created an instance
	// returns that instance instead of creating another, and Find locates
	// it. Adapters map it to the provider's client token / request ID and
	// tag the instance with it.
	Token   string
	Name    string
	Region  string
	Image   string
	Size    string
	Network string
	DiskGiB int
	// Tags label the instance (meridian-provision, meridian-server,
	// meridian-account) so cleanup and operators can find it.
	Tags      map[string]string
	Bootstrap Bootstrap
}

// InstanceState is what the provider reports for an instance.
type InstanceState string

const (
	InstancePending    InstanceState = "pending"
	InstanceRunning    InstanceState = "running"
	InstanceTerminated InstanceState = "terminated" // stopped for good or deleted
	InstanceFailed     InstanceState = "failed"     // provider could not start it
)

// Instance is a provider instance.
type Instance struct {
	ID      string
	State   InstanceState
	Address string // public or private address, informational
}

// Provider is a cloud adapter (cards 31-33). Every method may be retried:
// Create is idempotent by CreateRequest.Token and Delete by instance ID.
// Errors that retrying cannot fix (bad credentials, quota exceeded, unknown
// image) should be wrapped with Permanent; anything else is retried with
// backoff.
type Provider interface {
	Name() apiv1.CloudProvider
	// Validate checks that the credentials work and hold the permissions
	// provisioning needs.
	Validate(ctx context.Context, cred Credential) (Access, error)
	// Catalog lists regions, images, sizes with list prices, networks and
	// the disk type. Schema and AccountID are filled in by the engine.
	Catalog(ctx context.Context, cred Credential) (apiv1.CloudCatalog, error)
	Create(ctx context.Context, cred Credential, req CreateRequest) (Instance, error)
	// Find returns the instance created with token in region, nil if none.
	Find(ctx context.Context, cred Credential, region, token string) (*Instance, error)
	// Get returns the instance, nil if it no longer exists.
	Get(ctx context.Context, cred Credential, region, id string) (*Instance, error)
	// Delete removes the instance and its boot disk; deleting an instance
	// that no longer exists succeeds.
	Delete(ctx context.Context, cred Credential, region, id string) error
}

// permanentError marks failures retrying cannot fix.
type permanentError struct{ err error }

func (p *permanentError) Error() string { return p.err.Error() }
func (p *permanentError) Unwrap() error { return p.err }

// Permanent marks err as not retryable (nil stays nil).
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err}
}

// IsPermanent reports whether err was marked with Permanent.
func IsPermanent(err error) bool {
	var p *permanentError
	return errors.As(err, &p)
}

func errorMessage(err error) string {
	var e *apiv1.Error
	if errors.As(err, &e) {
		return e.Message
	}
	return err.Error()
}
