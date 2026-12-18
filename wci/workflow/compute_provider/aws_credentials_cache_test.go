package computeprovider

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	smithy "github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.temporal.io/auto-scaled-workers/wci/client"
)

const (
	testIntermediaryA = "arn:aws:iam::111111111111:role/IntermediaryA"
	testIntermediaryB = "arn:aws:iam::222222222222:role/IntermediaryB"
	testIntermediaryC = "arn:aws:iam::333333333333:role/IntermediaryC"
	testUserRole      = "arn:aws:iam::444444444444:role/User"
)

// countingSTS counts AssumeRole calls per role ARN and returns the queued error
// for a role, if any, once.
type countingSTS struct {
	mu     sync.Mutex
	calls  map[string]int
	errors map[string][]error
}

func (f *countingSTS) AssumeRole(_ context.Context, in *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	arn := aws.ToString(in.RoleArn)
	f.calls[arn]++
	if q := f.errors[arn]; len(q) > 0 {
		f.errors[arn] = q[1:]
		return nil, q[0]
	}
	return &sts.AssumeRoleOutput{Credentials: &ststypes.Credentials{
		AccessKeyId:     aws.String("AKID"),
		SecretAccessKey: aws.String("SECRET"),
		SessionToken:    aws.String("TOKEN"),
		Expiration:      aws.Time(time.Now().Add(time.Hour)),
	}}, nil
}

func (f *countingSTS) failNext(arn string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errors[arn] = append(f.errors[arn], err)
}

func (f *countingSTS) count(arn string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[arn]
}

func resetAWSCredentialCachesForTest() {
	baseConfigCache.mu.Lock()
	baseConfigCache.configs = map[string]aws.Config{}
	baseConfigCache.mu.Unlock()
	intermediaryCache.mu.Lock()
	intermediaryCache.configs = map[string]aws.Config{}
	intermediaryCache.mu.Unlock()
}

func intermediaryCacheLen() int {
	intermediaryCache.mu.Lock()
	defer intermediaryCache.mu.Unlock()
	return len(intermediaryCache.configs)
}

// setupCredentialCacheTest swaps in a counting STS and a stub base-config loader.
func setupCredentialCacheTest(t *testing.T) (*countingSTS, *int) {
	fake := &countingSTS{calls: map[string]int{}, errors: map[string][]error{}}
	loads := 0
	var loadsMu sync.Mutex

	origLoad, origInter, origSTS := loadDefaultAWSConfigFn, newIntermediarySTSClientFn, newSTSClientFn
	resetAWSCredentialCachesForTest()
	t.Cleanup(func() {
		loadDefaultAWSConfigFn, newIntermediarySTSClientFn, newSTSClientFn = origLoad, origInter, origSTS
		resetAWSCredentialCachesForTest()
	})

	loadDefaultAWSConfigFn = func(_ context.Context, region string) (aws.Config, error) {
		loadsMu.Lock()
		defer loadsMu.Unlock()
		loads++
		return aws.Config{Region: region}, nil
	}
	newIntermediarySTSClientFn = func(cfg aws.Config) stscreds.AssumeRoleAPIClient { return signingSTS{cfg, fake} }
	newSTSClientFn = func(cfg aws.Config) stsAPI { return signingSTS{cfg, fake} }
	return fake, &loads
}

// signingSTS resolves the caller's credentials before each call, as request
// signing does, so parent chain steps get assumed.
type signingSTS struct {
	cfg  aws.Config
	fake *countingSTS
}

func (s signingSTS) AssumeRole(ctx context.Context, in *sts.AssumeRoleInput, optFns ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	if s.cfg.Credentials != nil {
		if _, err := s.cfg.Credentials.Retrieve(ctx); err != nil {
			return nil, err
		}
	}
	return s.fake.AssumeRole(ctx, in, optFns...)
}

func chain(arns ...string) [][]client.AWSIAMRoleRequest {
	steps := make([][]client.AWSIAMRoleRequest, 0, len(arns))
	for _, arn := range arns {
		steps = append(steps, []client.AWSIAMRoleRequest{{RoleARN: arn, RoleSessionName: "session"}})
	}
	return steps
}

func TestBuildAWSConfig_CachesBaseAndIntermediaryOnly(t *testing.T) {
	fake, loads := setupCredentialCacheTest(t)

	for range 3 {
		_, err := buildAWSConfig(t.Context(), "us-east-1", testUserRole, nil, chain(testIntermediaryA, testIntermediaryB))
		require.NoError(t, err)
	}

	assert.Equal(t, 1, *loads)
	assert.Equal(t, 1, fake.count(testIntermediaryA))
	assert.Equal(t, 1, fake.count(testIntermediaryB))
	assert.Equal(t, 3, fake.count(testUserRole))
}

func TestBuildAWSConfig_SeparateEntriesPerRegionAndPrefix(t *testing.T) {
	fake, loads := setupCredentialCacheTest(t)

	_, err := buildAWSConfig(t.Context(), "us-east-1", "", nil, chain(testIntermediaryA))
	require.NoError(t, err)
	_, err = buildAWSConfig(t.Context(), "us-west-2", "", nil, chain(testIntermediaryA))
	require.NoError(t, err)
	assert.Equal(t, 2, *loads)
	assert.Equal(t, 2, fake.count(testIntermediaryA))

	// Same role at step 2, reached through different step-1 roles.
	_, err = buildAWSConfig(t.Context(), "us-east-1", "", nil, chain(testIntermediaryA, testIntermediaryC))
	require.NoError(t, err)
	_, err = buildAWSConfig(t.Context(), "us-east-1", "", nil, chain(testIntermediaryB, testIntermediaryC))
	require.NoError(t, err)
	assert.Equal(t, 2, fake.count(testIntermediaryC))
}

func TestBuildAWSConfig_UserRoleAuthErrorEvictsChain(t *testing.T) {
	fake, _ := setupCredentialCacheTest(t)
	roles := chain(testIntermediaryA, testIntermediaryB)

	_, err := buildAWSConfig(t.Context(), "us-east-1", testUserRole, nil, roles)
	require.NoError(t, err)

	fake.failNext(testUserRole, &mockAPIError{code: "ExpiredToken"})
	_, err = buildAWSConfig(t.Context(), "us-east-1", testUserRole, nil, roles)
	require.Error(t, err)
	assert.NotErrorIs(t, err, errWCIOwned)
	assert.Zero(t, intermediaryCacheLen())

	_, err = buildAWSConfig(t.Context(), "us-east-1", testUserRole, nil, roles)
	require.NoError(t, err)
	assert.Equal(t, 2, fake.count(testIntermediaryA))
	assert.Equal(t, 2, fake.count(testIntermediaryB))
}

func TestBuildAWSConfig_UserRoleAccessDeniedDoesNotEvict(t *testing.T) {
	for _, code := range []string{"AccessDenied", "AccessDeniedException"} {
		t.Run(code, func(t *testing.T) {
			fake, _ := setupCredentialCacheTest(t)
			roles := chain(testIntermediaryA, testIntermediaryB)

			_, err := buildAWSConfig(t.Context(), "us-east-1", testUserRole, nil, roles)
			require.NoError(t, err)

			fake.failNext(testUserRole, &mockAPIError{code: code})
			_, err = buildAWSConfig(t.Context(), "us-east-1", testUserRole, nil, roles)
			require.Error(t, err)
			assert.NotErrorIs(t, err, errWCIOwned)
			assert.Equal(t, 2, intermediaryCacheLen())

			_, err = buildAWSConfig(t.Context(), "us-east-1", testUserRole, nil, roles)
			require.NoError(t, err)
			assert.Equal(t, 1, fake.count(testIntermediaryA))
			assert.Equal(t, 1, fake.count(testIntermediaryB))
		})
	}
}

func TestBuildBaseAWSConfig_IntermediaryAuthErrorEvictsChain(t *testing.T) {
	fake, _ := setupCredentialCacheTest(t)
	roles := chain(testIntermediaryA, testIntermediaryB)

	fake.failNext(testIntermediaryB, &mockAPIError{code: "ExpiredToken"})
	_, err := buildBaseAWSConfig(t.Context(), "us-east-1", roles)
	require.Error(t, err)
	require.ErrorIs(t, err, errWCIOwned)
	assert.Equal(t, FailureInternal, classifyAWSFailure(err))
	assert.Zero(t, intermediaryCacheLen())

	_, err = buildBaseAWSConfig(t.Context(), "us-east-1", roles)
	require.NoError(t, err)
	assert.Equal(t, 2, fake.count(testIntermediaryA))
}

func TestBuildAWSConfig_NonAuthErrorsDoNotEvict(t *testing.T) {
	fake, _ := setupCredentialCacheTest(t)
	roles := chain(testIntermediaryA, testIntermediaryB)

	fake.failNext(testIntermediaryB, &mockFaultError{code: "Throttling", fault: smithy.FaultClient})
	_, err := buildBaseAWSConfig(t.Context(), "us-east-1", roles)
	require.Error(t, err)
	assert.Equal(t, 2, intermediaryCacheLen())

	_, err = buildAWSConfig(t.Context(), "us-east-1", testUserRole, nil, roles)
	require.NoError(t, err)
	fake.failNext(testUserRole, &mockFaultError{code: "InternalFailure", fault: smithy.FaultServer})
	_, err = buildAWSConfig(t.Context(), "us-east-1", testUserRole, nil, roles)
	require.Error(t, err)
	assert.Equal(t, 2, intermediaryCacheLen())

	_, err = buildAWSConfig(t.Context(), "us-east-1", testUserRole, nil, roles)
	require.NoError(t, err)
	assert.Equal(t, 1, fake.count(testIntermediaryA))
}

func TestVerifyExternalIDEnforced_EvictsOnlyOnUnexpectedAuthErrors(t *testing.T) {
	fake, _ := setupCredentialCacheTest(t)
	roles := chain(testIntermediaryA)

	fake.failNext(testUserRole, &mockAPIError{code: "AccessDenied"})
	require.NoError(t, verifyExternalIDEnforced(t.Context(), "us-east-1", testUserRole, roles))
	fake.failNext(testUserRole, &mockAPIError{code: "AccessDenied"})
	require.NoError(t, verifyExternalIDEnforced(t.Context(), "us-east-1", testUserRole, roles))
	assert.Equal(t, 1, fake.count(testIntermediaryA))

	fake.failNext(testUserRole, &mockAPIError{code: "ExpiredToken"})
	require.Error(t, verifyExternalIDEnforced(t.Context(), "us-east-1", testUserRole, roles))
	assert.Zero(t, intermediaryCacheLen())

	fake.failNext(testUserRole, &mockAPIError{code: "AccessDenied"})
	require.NoError(t, verifyExternalIDEnforced(t.Context(), "us-east-1", testUserRole, roles))
	assert.Equal(t, 2, fake.count(testIntermediaryA))
}

func TestBuildBaseAWSConfig_LoadErrorNotCached(t *testing.T) {
	_, loads := setupCredentialCacheTest(t)
	stubbed := loadDefaultAWSConfigFn
	fail := true
	loadDefaultAWSConfigFn = func(ctx context.Context, region string) (aws.Config, error) {
		cfg, _ := stubbed(ctx, region)
		if fail {
			return aws.Config{}, errors.New("no credentials")
		}
		return cfg, nil
	}

	_, err := buildBaseAWSConfig(t.Context(), "us-east-1", nil)
	require.ErrorIs(t, err, errWCIOwned)

	fail = false
	_, err = buildBaseAWSConfig(t.Context(), "us-east-1", nil)
	require.NoError(t, err)
	assert.Equal(t, 2, *loads)
}

func TestBuildBaseAWSConfig_ConcurrentCallersShareChain(t *testing.T) {
	fake, loads := setupCredentialCacheTest(t)
	roles := chain(testIntermediaryA, testIntermediaryB)

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			_, err := buildAWSConfig(t.Context(), "us-east-1", testUserRole, nil, roles)
			assert.NoError(t, err)
		})
	}
	wg.Wait()

	assert.LessOrEqual(t, *loads, 20)
	assert.Equal(t, 1, fake.count(testIntermediaryA))
	assert.Equal(t, 1, fake.count(testIntermediaryB))
	assert.Equal(t, 20, fake.count(testUserRole))
}
