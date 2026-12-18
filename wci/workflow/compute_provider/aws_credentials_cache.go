package computeprovider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithy "github.com/aws/smithy-go"

	"go.temporal.io/auto-scaled-workers/wci/client"
)

// Seams so tests can count loads and AssumeRole calls without touching AWS.
var (
	loadDefaultAWSConfigFn = func(ctx context.Context, region string) (aws.Config, error) {
		return config.LoadDefaultConfig(ctx, config.WithRegion(region))
	}
	newIntermediarySTSClientFn = func(cfg aws.Config) stscreds.AssumeRoleAPIClient {
		return sts.NewFromConfig(cfg)
	}
)

// Process-wide caches of the base config per region and of intermediary-role
// credential providers. They store providers, not raw credentials: the AWS SDK
// (aws.CredentialsCache + stscreds) handles AssumeRole refresh, expiry and
// back-off. Caching only lets those providers be shared across compute calls,
// which reduces AssumeRole load on the system accounts.
//
// An intermediary role is an IAM role between the runtime environment's
// credentials and the user's compute-config role. Together the intermediary
// roles act as service-account roles that users add to their trust policies,
// so those policies are not tied to the runtime's underlying infrastructure.
// Multiple layers keep infrastructure-specific trust close to the runtime while
// users still see a stable set of roles and accounts.
//
// Each step is keyed by region plus the full selected path up to that step
// (see intermediaryChainKeys), because a step's credentials depend on every
// earlier role. For example:
//
//	intermediaryRoles = [
//	  [Layer1-A-Arn, Layer1-B-Arn],
//	  [Layer2-A-Arn, Layer2-B-Arn],
//	]
//
// yields 2 cached providers for Layer1 and 4 for Layer2, one per Layer1 →
// Layer2 path; Layer1-A → Layer2-B and Layer1-B → Layer2-B are separate entries.
//
// The user role is never cached; user-role credentials must never be stored here.
var (
	baseConfigCache   = &awsBaseConfigCache{configs: map[string]aws.Config{}}
	intermediaryCache = &awsIntermediaryCache{configs: map[string]aws.Config{}}
)

type awsBaseConfigCache struct {
	mu      sync.Mutex
	configs map[string]aws.Config
}

func (c *awsBaseConfigCache) get(ctx context.Context, region string) (aws.Config, error) {
	c.mu.Lock()
	cfg, ok := c.configs[region]
	c.mu.Unlock()
	if ok {
		return cfg, nil
	}

	cfg, err := loadDefaultAWSConfigFn(ctx, region)
	if err != nil {
		return aws.Config{}, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// A concurrent loader may have won; keep its config so all callers share one.
	if existing, ok := c.configs[region]; ok {
		return existing, nil
	}
	c.configs[region] = cfg
	return cfg, nil
}

type awsIntermediaryCache struct {
	mu      sync.Mutex
	configs map[string]aws.Config
}

func (c *awsIntermediaryCache) getOrCreate(key string, parent aws.Config, req client.AWSIAMRoleRequest) aws.Config {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cfg, ok := c.configs[key]; ok {
		return cfg
	}
	cfg := parent.Copy()
	cfg.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(newIntermediarySTSClientFn(parent), req.RoleARN, func(o *stscreds.AssumeRoleOptions) {
		o.RoleSessionName = req.RoleSessionName
		if req.ExternalID != nil && *req.ExternalID != "" {
			o.ExternalID = req.ExternalID
		}
	}))
	c.configs[key] = cfg
	return cfg
}

func (c *awsIntermediaryCache) evict(keys []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range keys {
		delete(c.configs, k)
	}
}

// intermediaryChainKeys returns one key per step, each covering the region and
// every selected role up to and including that step.
func intermediaryChainKeys(region string, chain []client.AWSIAMRoleRequest) []string {
	keys := make([]string, 0, len(chain))
	var b strings.Builder
	fmt.Fprintf(&b, "%q", region)
	for _, req := range chain {
		externalID := ""
		if req.ExternalID != nil {
			externalID = *req.ExternalID
		}
		fmt.Fprintf(&b, "|%q|%q|%q", req.RoleARN, req.RoleSessionName, externalID)
		keys = append(keys, b.String())
	}
	return keys
}

var awsAuthErrorCodes = map[string]struct{}{
	"ExpiredToken":                {},
	"ExpiredTokenException":       {},
	"InvalidClientTokenId":        {},
	"AccessDenied":                {},
	"AccessDeniedException":       {},
	"UnrecognizedClientException": {},
	"SignatureDoesNotMatch":       {},
}

// awsCallerCredentialErrorCodes are auth codes that blame the signing credentials.
// AccessDenied is excluded: on a user AssumeRole it comes from the user's trust policy.
var awsCallerCredentialErrorCodes = map[string]struct{}{
	"ExpiredToken":                {},
	"ExpiredTokenException":       {},
	"InvalidClientTokenId":        {},
	"UnrecognizedClientException": {},
	"SignatureDoesNotMatch":       {},
}

func isAWSAuthError(err error) bool {
	return hasAWSErrorCode(err, awsAuthErrorCodes)
}

func isAWSCallerCredentialError(err error) bool {
	return hasAWSErrorCode(err, awsCallerCredentialErrorCodes)
}

func hasAWSErrorCode(err error, codes map[string]struct{}) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	_, ok := codes[apiErr.ErrorCode()]
	return ok
}
