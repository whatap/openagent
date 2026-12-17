package awsauth

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func isolateAWSEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY",
		"AWS_SESSION_TOKEN", "AWS_REGION", "AWS_DEFAULT_REGION", "AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_ENDPOINT_URL", "AWS_MAX_ATTEMPTS", "AWS_RETRY_MODE"} {
		t.Setenv(key, "")
	}
	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

func TestValidateRole(t *testing.T) {
	cases := []struct {
		role, externalID, want string
	}{
		{"", "", ""},
		{"arn:aws:iam::111122223333:role/WhatapEvents", "", ""},
		{"arn:aws-cn:iam::111122223333:role/path/WhatapEvents", "ext-id_1:2", ""},
		{"arn:aws:iam::123:user/someone", "", "roleArn: expected arn:aws:iam::<account>:role/<name>"},
		{"arn:aws:iam::111122223333:user/someone", "", "roleArn: expected"},
		{"", "abc123", "externalId: needs roleArn"},
		{"arn:aws:iam::111122223333:role/R", "x", "externalId: must be 2-1224 characters"},
		{"arn:aws:iam::111122223333:role/R", "bad id!", "externalId: must be 2-1224 characters"},
	}
	for _, tc := range cases {
		err := ValidateRole(tc.role, tc.externalID)
		if tc.want == "" {
			if err != nil {
				t.Errorf("ValidateRole(%q, %q) = %v", tc.role, tc.externalID, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ValidateRole(%q, %q) = %v, want %q", tc.role, tc.externalID, err, tc.want)
		}
		if err != nil && (strings.Contains(err.Error(), "111122223333") || strings.Contains(err.Error(), "bad id")) {
			t.Errorf("message echoes the value: %v", err)
		}
	}
}

func TestMaskAccounts(t *testing.T) {
	in := "User: arn:aws:sts::111122223333:assumed-role/R/s; 1795575481123 ms; ABC111122223333"
	want := "User: arn:aws:sts::<account>:assumed-role/R/s; 1795575481123 ms; ABC111122223333"
	if got := MaskAccounts(in); got != want {
		t.Fatalf("MaskAccounts = %q, want %q", got, want)
	}
}

func TestLoadConfigAssumesRoleOnTopOfTheChain(t *testing.T) {
	isolateAWSEnv(t)
	static := awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("AKIDBASECHAIN", "base-secret", ""))
	plain, err := LoadConfig(context.Background(), Settings{Region: "us-east-1"}, static)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Region != "us-east-1" {
		t.Fatalf("region %q", plain.Region)
	}
	creds, err := plain.Credentials.Retrieve(context.Background())
	if err != nil || creds.AccessKeyID != "AKIDBASECHAIN" {
		t.Fatalf("default chain credentials %v %v", creds.AccessKeyID, err)
	}
	retryer := plain.Retryer()
	if retryer.MaxAttempts() != 5 {
		t.Fatalf("max attempts %d", retryer.MaxAttempts())
	}
	if _, ok := retryer.(*retry.Standard); !ok {
		t.Fatalf("retryer %T", retryer)
	}

	assumed, err := LoadConfig(context.Background(), Settings{RoleARN: "arn:aws:iam::111122223333:role/R", SessionName: "s", Region: "us-east-2"}, static)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := assumed.Credentials.(*aws.CredentialsCache); !ok || assumed.Region != "us-east-2" {
		t.Fatalf("assumed-role credentials %T region %q", assumed.Credentials, assumed.Region)
	}
	InvalidateCredentials(&assumed)
	InvalidateCredentials(nil)
}
