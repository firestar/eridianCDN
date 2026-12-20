package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// API versions of the AWS query protocols.
const (
	ec2Version = "2016-11-15"
	stsVersion = "2011-06-15"
	// The Price List Query API has endpoints only in a few regions.
	pricingRegion = "us-east-1"
	maxBody       = 16 << 20
)

// apiError is an error response from AWS.
type apiError struct {
	Service   string
	Status    int
	Code      string
	Message   string
	RequestID string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("aws %s: %s: %s", e.Service, e.Code, e.Message)
}

func codeOf(err error) string {
	var e *apiError
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// Error codes by how the adapter treats them.
var (
	authCodes = set("AuthFailure", "UnauthorizedOperation", "InvalidClientTokenId", "SignatureDoesNotMatch",
		"IncompleteSignature", "MissingAuthenticationToken", "ExpiredToken", "ExpiredTokenException", "AccessDenied",
		"AccessDeniedException", "UnrecognizedClientException", "OptInRequired", "Blocked", "PendingVerification",
		"InvalidSignatureException", "UnauthorizedException")
	quotaCodes = set("InstanceLimitExceeded", "VcpuLimitExceeded", "VolumeLimitExceeded", "MaxIOPSLimitExceeded",
		"ResourceLimitExceeded", "InsufficientFreeAddressesInSubnet", "TagLimitExceeded", "LimitExceededException")
	retryCodes = set("RequestLimitExceeded", "Throttling", "ThrottlingException", "TooManyRequestsException",
		"RequestThrottled", "RequestThrottledException", "InternalError", "InternalFailure", "InternalErrorException",
		"InternalServerError", "ServiceUnavailable", "ServiceUnavailableException", "Unavailable", "RequestTimeout",
		"RequestTimeoutException", "InsufficientInstanceCapacity", "InsufficientCapacity", "IDPCommunicationError",
		"EC2ThrottledException", "PriorRequestNotComplete")
	invalidCodes = set("InvalidParameter", "InvalidParameterValue", "InvalidParameterCombination", "MissingParameter",
		"UnknownParameter", "Unsupported", "UnsupportedOperation", "IdempotentParameterMismatch", "InvalidBlockDeviceMapping",
		"ValidationError", "ValidationException", "InvalidParameterException", "InvalidInput", "InvalidUserData.Malformed",
		"InvalidAMIID.Malformed", "InvalidAMIID.NotFound", "InvalidAMIID.Unavailable", "InvalidSubnetID.NotFound",
		"InvalidSubnetID.Malformed", "InvalidInstanceType", "InvalidNextTokenException", "VPCIdNotSpecified",
		"InvalidSubnet", "InvalidVpcID.NotFound", "InvalidAvailabilityZone", "InvalidRegion")
)

func set(vs ...string) map[string]bool {
	m := make(map[string]bool, len(vs))
	for _, v := range vs {
		m[v] = true
	}
	return m
}

func retryable(err error) bool {
	if err == nil || cloud.IsPermanent(err) {
		return false
	}
	var e *apiError
	if errors.As(err, &e) {
		return retryCodes[e.Code] || e.Status >= 500
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// classify turns a transport or AWS error into the apiv1 error the engine
// sees, wrapped with cloud.Permanent when retrying cannot help. Messages
// name the AWS code; authentication failures never echo AWS's message
// (some services include the string to sign).
func classify(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return apiv1.NewError(apiv1.CodeDeadlineExceeded, "aws: request timed out")
	}
	var e *apiError
	if !errors.As(err, &e) {
		var ae *apiv1.Error
		if errors.As(err, &ae) {
			return err
		}
		return apiv1.Errorf(apiv1.CodeUnavailable, "aws: %s", trim(err.Error()))
	}
	msg := fmt.Sprintf("aws %s: %s: %s", e.Service, e.Code, trim(e.Message))
	switch {
	case authCodes[e.Code]:
		return cloud.Permanent(apiv1.Errorf(apiv1.CodePermissionDenied, "aws %s: %s: the credentials were rejected or lack a permission", e.Service, e.Code))
	case quotaCodes[e.Code]:
		return cloud.Permanent(apiv1.NewError(apiv1.CodeResourceExhausted, msg))
	case invalidCodes[e.Code]:
		return cloud.Permanent(apiv1.NewError(apiv1.CodeInvalidArgument, msg))
	case retryCodes[e.Code] || e.Status >= 500:
		return apiv1.NewError(apiv1.CodeUnavailable, msg)
	default:
		// Unknown client errors: let the engine's bounded job retries decide.
		return apiv1.NewError(apiv1.CodeUnavailable, msg)
	}
}

func trim(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// deniedCodes are the answers that clearly mean "this action is not
// allowed" (as opposed to bad keys or a disabled region).
var deniedCodes = set("UnauthorizedOperation", "AccessDenied", "AccessDeniedException", "UnauthorizedException")

// classifyAction is classify for a call of one API action: a permission
// denial names the action ("ec2:RunInstances") so the operator knows
// what to add to the policy (detail "action").
func classifyAction(err error, action string) error {
	if err == nil {
		return nil
	}
	var e *apiError
	if errors.As(err, &e) && deniedCodes[e.Code] {
		return cloud.Permanent(apiv1.Errorf(apiv1.CodePermissionDenied,
			"aws %s: %s: the credentials are not allowed to call %s; add it to the eridian-provisioner policy (or lift the service control policy that blocks it)",
			e.Service, e.Code, action).WithDetail("action", action))
	}
	return classify(err)
}

// inRegion is classifyAction with the region named in the message.
func inRegion(region, action string, err error) error {
	err = classifyAction(err, action)
	var e *apiv1.Error
	if err == nil || !errors.As(err, &e) || strings.HasPrefix(e.Message, region+":") {
		return err
	}
	c := *e
	c.Message = region + ": " + e.Message
	if c.Details == nil || c.Details["region"] == "" {
		c = *c.WithDetail("region", region)
	}
	if cloud.IsPermanent(err) {
		return cloud.Permanent(&c)
	}
	return &c
}

// client sends signed requests with bounded retries of transient failures
// (throttling, 5xx, network). Every request it retries is idempotent:
// reads, TerminateInstances, and RunInstances with a ClientToken.
type client struct {
	http     *http.Client
	endpoint func(service, region string) string
	now      func() time.Time
	attempts int
	backoff  time.Duration
}

func defaultEndpoint(service, region string) string {
	switch service {
	case "pricing":
		return "https://api.pricing." + region + ".amazonaws.com/"
	default:
		return "https://" + service + "." + region + ".amazonaws.com/"
	}
}

func (c *client) do(ctx context.Context, k keys, service, region string, build func() (*http.Request, []byte, error), decode func(status int, body []byte) error) error {
	var last error
	for attempt := 0; attempt < c.attempts; attempt++ {
		if attempt > 0 {
			d := c.backoff << (attempt - 1)
			d = d/2 + rand.N(d/2+1)
			t := time.NewTimer(d)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
			}
		}
		req, body, err := build()
		if err != nil {
			return err
		}
		req = req.WithContext(ctx)
		sign(req, body, k, region, service, c.now())
		res, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			last = err
			continue
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
		res.Body.Close()
		if err != nil {
			last = err
			continue
		}
		last = decode(res.StatusCode, b)
		if !retryable(last) {
			return last
		}
	}
	return last
}

// query calls an AWS query-protocol API (EC2, STS) and decodes the XML
// response into out.
func (c *client) query(ctx context.Context, k keys, service, region string, params url.Values, out any) error {
	version := ec2Version
	if service == "sts" {
		version = stsVersion
	}
	params.Set("Version", version)
	body := []byte(params.Encode())
	endpoint := c.endpoint(service, region)
	return c.do(ctx, k, service, region, func() (*http.Request, []byte, error) {
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
		return req, body, nil
	}, func(status int, b []byte) error {
		if status/100 != 2 {
			return xmlError(service, status, b)
		}
		if out == nil {
			return nil
		}
		if err := xml.Unmarshal(b, out); err != nil {
			return &apiError{Service: service, Status: 502, Code: "InternalFailure", Message: "malformed response: " + err.Error()}
		}
		return nil
	})
}

func xmlError(service string, status int, b []byte) error {
	var x struct {
		Errors []struct {
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		} `xml:"Errors>Error"`
		Error struct {
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		} `xml:"Error"`
		RequestID  string `xml:"RequestID"`
		RequestID2 string `xml:"RequestId"`
	}
	e := &apiError{Service: service, Status: status}
	if xml.Unmarshal(b, &x) == nil {
		e.RequestID = x.RequestID + x.RequestID2
		if len(x.Errors) > 0 {
			e.Code, e.Message = x.Errors[0].Code, x.Errors[0].Message
		} else {
			e.Code, e.Message = x.Error.Code, x.Error.Message
		}
	}
	if e.Code == "" {
		e.Code = fmt.Sprintf("HTTP%d", status)
		e.Message = http.StatusText(status)
	}
	return e
}

// jsonCall calls an AWS JSON 1.1 API (the Price List Query API).
func (c *client) jsonCall(ctx context.Context, k keys, service, region, target string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	endpoint := c.endpoint(service, region)
	return c.do(ctx, k, service, region, func() (*http.Request, []byte, error) {
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		req.Header.Set("X-Amz-Target", target)
		return req, body, nil
	}, func(status int, b []byte) error {
		if status/100 != 2 {
			var x struct {
				Type    string `json:"__type"`
				Message string `json:"message"`
				Msg2    string `json:"Message"`
			}
			e := &apiError{Service: service, Status: status}
			if json.Unmarshal(b, &x) == nil {
				t := x.Type
				if i := strings.LastIndexByte(t, '#'); i >= 0 {
					t = t[i+1:]
				}
				e.Code, e.Message = t, x.Message+x.Msg2
			}
			if e.Code == "" {
				e.Code, e.Message = fmt.Sprintf("HTTP%d", status), http.StatusText(status)
			}
			return e
		}
		if err := json.Unmarshal(b, out); err != nil {
			return &apiError{Service: service, Status: 502, Code: "InternalFailure", Message: "malformed response: " + err.Error()}
		}
		return nil
	})
}
