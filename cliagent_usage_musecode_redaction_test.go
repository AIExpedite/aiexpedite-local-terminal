package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

/* --------------------------------------------------------------------------
   cliagent_usage_musecode_redaction_test.go — the subscription tier is the one
   piece of provider text Muse Code's quota capture keeps. Nothing else in the
   record, no secret-shaped tier and no tier id may reach the cache file, the
   published usage, the signed receipt or the log.
   ------------------------------------------------------------------------ */

// museSecretBlob is an opaque run long enough to read as a token.
var museSecretBlob = "tierblobsentinel" + strings.Repeat("Ab1_", 20)

// museAWSKeyID is AWS's documented example access key id.
const museAWSKeyID = "AKIAIOSFODNN7EXAMPLE"

// museRedactionForbidden is every planted value, and every raw payload key that
// would show a record was stored or sent whole. SECRET is museAuthFixture's.
var museRedactionForbidden = []string{
	"SECRET", "credential-sentinel", "prompt-sentinel", "tierblobsentinel", museAWSKeyID, "27681631238169137",
	"access_token", "api_key", "prompt", "allowance", "used_percent", "as_of_ms", "payload_type", `"tier"`,
}

func assertNoMuseSecrets(t *testing.T, what, body string) {
	t.Helper()
	for _, forbidden := range museRedactionForbidden {
		if strings.Contains(body, forbidden) {
			t.Fatalf("%s carries %q: %s", what, forbidden, body)
		}
	}
}

func TestMuseCodeTierCapture_CarriesOnlyTheAcceptedName(t *testing.T) {
	// Planted beside the tier, inside the allowance and the serve payload alike.
	const beside = `"access_token":"credential-sentinel","rawConfig":{"api_key":"credential-sentinel"},"prompt":"prompt-sentinel",`
	surfaces := map[string]func(t *testing.T, tierMember string, now time.Time){
		"exec run": func(t *testing.T, tierMember string, now time.Time) {
			if !newMuseCodeRunUsageCapture().Line(museWithRunTier(museRunRecordNow(3, 40, now), beside+tierMember), now) {
				t.Fatal("the run's reading must be kept")
			}
		},
		"serve host": func(t *testing.T, tierMember string, now time.Time) {
			payload := museUsageJSONWithTier(beside+tierMember, now.Add(time.Hour), now.Add(72*time.Hour), now)
			newMuseCodeMSPObserver("s1", museDevAccountKey())(
				fmt.Sprintf(`{"jsonrpc":"2.0","method":"usage/changed","params":%s}`, payload))
		},
	}
	tiers := map[string]struct{ value, plan string }{
		"a name":          {museRunTierName, museRunTierName},
		"an id":           {"27681631238169137", ""},
		"a bearer header": {"Authorization: Bearer credential-sentinel", ""},
		"a key pair":      {"api_key=credential-sentinel", ""},
		"a token pair":    {"token: credential-sentinel-value", ""},
		"an oauth url":    {"https://example.com/oauth?code=credential-sentinel", ""},
		"an opaque blob":  {museSecretBlob, ""},
		"a bare bearer":   {"Bearer credential-sentinel", ""},
		"a password pair": {"password=credential-sentinel", ""},
		"url credentials": {"https://dev:credential-sentinel@example.com", ""},
		"a github token":  {"ghp_tierblobsentinel" + strings.Repeat("a1", 12), ""},
		"an aws key id":   {museAWSKeyID, ""},
	}
	for surface, capture := range surfaces {
		for name, tier := range tiers {
			t.Run(surface+"/"+name, func(t *testing.T) {
				home := isolateMuseCodeHome(t)
				writeMuseConfig(t, home, "auth.json", museAuthFixture)
				now := time.Now()
				var usage *cliAgentUsage
				logged := captureStdoutStderr(t, func() {
					capture(t, fmt.Sprintf(`"tier":%q,`, tier.value), now)
					usage, _ = museCodeUsageParser{}.Parse(home, detectedCLIAgent{Detected: true}, now)
				})
				// The quota landed, so what follows is not vacuous.
				if usage.Plan != tier.plan || !museCodeUsageMetricsNumeric(usage.Metrics) {
					t.Fatalf("plan=%q want %q, metrics=%#v", usage.Plan, tier.plan, usage.Metrics)
				}
				cache, err := os.ReadFile(museCodeUsageLiveCachePath())
				if err != nil {
					t.Fatal(err)
				}
				receipt, _, _, err := canonicalCLIUsageRefreshReceipt("r1", now.UnixMilli(), true, []cliAgentUsage{*usage}, nil)
				if err != nil {
					t.Fatalf("canonical receipt: %v", err)
				}
				assertNoMuseSecrets(t, "the cache file", string(cache))
				assertNoMuseSecrets(t, "the published usage", string(mustJSON(t, usage)))
				assertNoMuseSecrets(t, "the canonical receipt", string(receipt))
				assertNoMuseSecrets(t, "the log", logged)
			})
		}
	}
}
