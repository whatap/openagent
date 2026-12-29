package healthevent

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/health"
	"github.com/aws/smithy-go"

	"open-agent/pkg/awsauth"
)

// SessionName is the RoleSessionName used when roleArn is set. It shows in
// the customer's CloudTrail as the caller of health:DescribeEvents.
const SessionName = "whatap-openagent-health-events"

// EventsAPI is the part of the AWS Health client the collector uses. Tests
// replace it.
type EventsAPI interface {
	DescribeEvents(ctx context.Context, params *health.DescribeEventsInput, optFns ...func(*health.Options)) (*health.DescribeEventsOutput, error)
}

// ClientFactory hands out the AWS Health client of an endpoint region for the
// credentials in cfg.
type ClientFactory interface {
	Client(ctx context.Context, cfg Config, region string) (EventsAPI, error)
	// InvalidateCredentials drops cached credentials, for example after an
	// expired-token error, so the next call fetches new ones.
	InvalidateCredentials(cfg Config)
}

type clientKey struct {
	roleARN    string
	externalID string
	region     string
}

// awsClientFactory keeps one client. When the role or the endpoint region
// changes (the active AWS Health region moved, as the agency handled it), the
// configuration and the client are built again; STS is then called in the
// new region as well.
type awsClientFactory struct {
	mu     sync.Mutex
	key    clientKey
	base   *aws.Config
	client *health.Client

	// Extra options for tests (endpoint, HTTP client, static credentials).
	loadOptions   []func(*awsconfig.LoadOptions) error
	healthOptions []func(*health.Options)
}

// NewAWSClientFactory returns the factory used by the agent and the dry run.
func NewAWSClientFactory() ClientFactory {
	return &awsClientFactory{}
}

func (f *awsClientFactory) Client(ctx context.Context, cfg Config, region string) (EventsAPI, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := clientKey{roleARN: cfg.RoleARN, externalID: cfg.ExternalID, region: region}
	if f.client != nil && f.key == key {
		return f.client, nil
	}
	// The same credential code as the RDS event collector (pkg/awsauth).
	base, err := awsauth.LoadConfig(ctx, awsauth.Settings{
		RoleARN:     cfg.RoleARN,
		ExternalID:  cfg.ExternalID,
		SessionName: SessionName,
		Region:      region,
	}, f.loadOptions...)
	if err != nil {
		return nil, err
	}
	opts := append([]func(*health.Options){func(o *health.Options) { o.Region = region }}, f.healthOptions...)
	f.base, f.key, f.client = &base, key, health.NewFromConfig(base, opts...)
	return f.client, nil
}

func (f *awsClientFactory) InvalidateCredentials(Config) {
	f.mu.Lock()
	defer f.mu.Unlock()
	awsauth.InvalidateCredentials(f.base)
}

// errorClass groups AWS errors by what the collector does about them.
type errorClass int

const (
	classOther errorClass = iota
	classAccessDenied
	classCredentials
	classThrottled
	classTimeout
	// classSubscription is SubscriptionRequiredException: the account has no
	// AWS Support plan that includes the AWS Health API. It is an account
	// state, not a failed request.
	classSubscription
)

func (c errorClass) String() string {
	switch c {
	case classAccessDenied:
		return "access-denied"
	case classCredentials:
		return "credentials"
	case classThrottled:
		return "throttled"
	case classTimeout:
		return "timeout"
	case classSubscription:
		return "subscription-required"
	}
	return "error"
}

// hint is the operator's next step for the class, written to the log.
func (c errorClass) hint() string {
	switch c {
	case classAccessDenied:
		return "check health:DescribeEvents on the role and, with roleArn, sts:AssumeRole plus the role's trust policy (and externalId)"
	case classCredentials:
		return "credentials are missing, invalid or expired; cached credentials were dropped and are fetched again next round"
	case classThrottled:
		return "AWS throttled DescribeEvents after SDK retries; the collector waits longer before the next try"
	case classTimeout:
		return "the round timed out; it is retried next round"
	case classSubscription:
		return "the AWS Health API needs a Business or higher AWS Support plan on this account; nothing is collected until the plan is active. The window moves on (as the agency did) and AWS is asked again every " + subscriptionRetry.String()
	}
	return "retried next round"
}

func classify(err error) errorClass {
	if err == nil {
		return classOther
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "SubscriptionRequiredException":
			return classSubscription
		case "AccessDenied", "AccessDeniedException", "UnauthorizedOperation", "AuthorizationError",
			"NotAuthorized", "UnauthorizedAccess":
			return classAccessDenied
		case "ExpiredToken", "ExpiredTokenException", "RequestExpired", "InvalidClientTokenId",
			"UnrecognizedClientException", "SignatureDoesNotMatch", "InvalidAccessKeyId",
			"IncompleteSignature", "MissingAuthenticationToken", "InvalidToken", "TokenRefreshRequired",
			"InvalidSignatureException":
			return classCredentials
		case "Throttling", "ThrottlingException", "ThrottledException", "RequestLimitExceeded",
			"TooManyRequestsException", "RequestThrottled", "RequestThrottledException",
			"SlowDown", "PriorRequestNotComplete", "BandwidthLimitExceeded":
			return classThrottled
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return classTimeout
	}
	// The credential chain reports a missing EC2 instance role or a failed
	// refresh without an AWS error code.
	msg := err.Error()
	for _, marker := range []string{"failed to retrieve credentials", "failed to refresh cached credentials", "no EC2 IMDS role found", "anonymous credentials"} {
		if strings.Contains(msg, marker) {
			return classCredentials
		}
	}
	return classOther
}
