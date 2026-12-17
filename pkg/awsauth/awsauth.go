// Package awsauth holds the AWS credential code shared by OpenAgent's AWS
// event collectors (pkg/rdsevent, pkg/healthevent): the SDK default credential
// chain, an optional assumed role on top of it, the SDK retry policy, the
// validation of roleArn/externalId and the masking of account numbers in logs.
package awsauth

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

const (
	// SDK-level retries handle throttling with exponential backoff and
	// jitter before an error reaches the collector.
	sdkMaxAttempts = 5
	sdkMaxBackoff  = 20 * time.Second
)

var (
	roleARNPattern = regexp.MustCompile(`^arn:aws(-[a-z]+)*:iam::[0-9]{12}:role/[A-Za-z0-9+=,.@_/-]+$`)
	externalIDChar = regexp.MustCompile(`^[A-Za-z0-9+=,.@:/_-]+$`)
	accountPattern = regexp.MustCompile(`\b[0-9]{12}\b`)
)

// Settings selects the credentials of one collector.
type Settings struct {
	// RoleARN, when set, is assumed with the credentials of the default chain.
	RoleARN string
	// ExternalID is sent with AssumeRole. It is only used with RoleARN.
	ExternalID string
	// SessionName is the RoleSessionName. It shows in the customer's
	// CloudTrail as the caller of the collector's API.
	SessionName string
	// Region is the region of the returned configuration; STS (AssumeRole)
	// is called there.
	Region string
}

// LoadConfig returns an AWS configuration that uses the SDK default
// credential chain (environment, shared files, ECS/EKS task roles, EC2
// instance role) and the shared retry policy. With RoleARN it assumes that
// role on top of the chain; aws.CredentialsCache renews the session before it
// expires. extra is applied last; tests use it for an endpoint, an HTTP
// client or static credentials.
func LoadConfig(ctx context.Context, s Settings, extra ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
	opts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRetryer(NewRetryer),
	}
	if s.Region != "" {
		opts = append(opts, awsconfig.WithRegion(s.Region))
	}
	opts = append(opts, extra...)
	base, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return aws.Config{}, err
	}
	if s.RoleARN != "" {
		// The STS client signs AssumeRole with the default chain; the service
		// clients built from the returned configuration use the assumed role.
		stsClient := sts.NewFromConfig(base)
		provider := stscreds.NewAssumeRoleProvider(stsClient, s.RoleARN, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = s.SessionName
			if s.ExternalID != "" {
				o.ExternalID = aws.String(s.ExternalID)
			}
		})
		base.Credentials = aws.NewCredentialsCache(provider)
	}
	return base, nil
}

// NewRetryer retries throttling and transient errors with exponential backoff
// and jitter. The client-side retry quota is off: a poller this small should
// not fail fast because earlier retries spent the token bucket.
func NewRetryer() aws.Retryer {
	return retry.NewStandard(func(o *retry.StandardOptions) {
		o.MaxAttempts = sdkMaxAttempts
		o.MaxBackoff = sdkMaxBackoff
		o.RateLimiter = ratelimit.None
	})
}

// InvalidateCredentials drops the cached credentials of cfg, for example
// after an expired-token error, so the next call fetches new ones. It does
// nothing for a nil configuration or uncached credentials.
func InvalidateCredentials(cfg *aws.Config) {
	if cfg == nil {
		return
	}
	if cache, ok := cfg.Credentials.(*aws.CredentialsCache); ok {
		cache.Invalidate()
	}
}

// ValidateRole checks roleArn and externalId. Messages never echo the values.
func ValidateRole(roleARN, externalID string) error {
	if roleARN != "" && !roleARNPattern.MatchString(roleARN) {
		return fmt.Errorf("roleArn: expected arn:aws:iam::<account>:role/<name>")
	}
	if externalID != "" {
		if roleARN == "" {
			return fmt.Errorf("externalId: needs roleArn (it is only sent with AssumeRole)")
		}
		if len(externalID) < 2 || len(externalID) > 1224 || !externalIDChar.MatchString(externalID) {
			return fmt.Errorf("externalId: must be 2-1224 characters of letters, digits and +=,.@:/-_")
		}
	}
	return nil
}

// MaskAccounts hides 12-digit AWS account numbers, for example in a role ARN
// or in an AccessDenied message, before they reach a log line.
func MaskAccounts(s string) string {
	return accountPattern.ReplaceAllString(s, "<account>")
}
