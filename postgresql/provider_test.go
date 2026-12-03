package postgresql

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

// testAccProviderFactories gives every acceptance test a provider of its own.
// The tests run in parallel (t.Parallel), and a provider instance shared
// between them would be configured by several tests at once.
var testAccProviderFactories = map[string]func() (*schema.Provider, error){
	"postgresql": func() (*schema.Provider, error) { return Provider(), nil },
}

// testAccProviderFactoriesFor serves p, a provider of the test's own, so that
// its Check functions can look at the client it was configured with.
func testAccProviderFactoriesFor(p *schema.Provider) map[string]func() (*schema.Provider, error) {
	return map[string]func() (*schema.Provider, error){
		"postgresql": func() (*schema.Provider, error) { return p, nil },
	}
}

// testAccEnvClient returns a client configured from the environment as it is
// now (a test may have changed it with t.Setenv). A pool it opens first is
// registered in dbRegistry with this client's settings, and the provider
// under test reuses it for the same DSN.
func testAccEnvClient(t *testing.T) *Client {
	t.Helper()
	p := Provider()
	if diags := p.Configure(context.Background(), terraform.NewResourceConfigRaw(nil)); diags != nil {
		t.Fatal(diags)
	}
	return p.Meta().(*Client)
}

// testAccProvider is configured once from the environment by testAccPreCheck.
// The test helpers (PreCheck, Check and CheckDestroy functions) use its client
// to inspect the server; the resources under test never use it.
var (
	testAccProvider          = Provider()
	testAccProviderConfigure sync.Once
	testAccProviderDiags     diag.Diagnostics
)

func TestProvider(t *testing.T) {
	if err := Provider().InternalValidate(); err != nil {
		t.Fatalf("err: %s", err)
	}
}

func TestProvider_impl(t *testing.T) {
	var _ = Provider()
}

func testAccPreCheck(t *testing.T) {
	var host string
	if host = os.Getenv("PGHOST"); host == "" {
		t.Fatal("PGHOST must be set for acceptance tests")
	}
	if v := os.Getenv("PGUSER"); v == "" {
		t.Fatal("PGUSER must be set for acceptance tests")
	}

	testAccProviderConfigure.Do(func() {
		testAccProviderDiags = testAccProvider.Configure(context.Background(), terraform.NewResourceConfigRaw(nil))
	})
	if testAccProviderDiags != nil {
		t.Fatal(testAccProviderDiags)
	}

	testAccCheckNoDefaultACLs(t)
}

func TestProviderConfigureBinaryParameters(t *testing.T) {
	tests := []struct {
		name string
		env  string
		raw  map[string]any
		want bool
	}{
		{name: "default", want: true},
		{name: "explicit true", raw: map[string]any{"binary_parameters": true}, want: true},
		{name: "explicit false", raw: map[string]any{"binary_parameters": false}, want: false},
		{name: "env false", env: "false", want: false},
		{name: "env true", env: "true", want: true},
		{name: "explicit false overrides env", env: "true", raw: map[string]any{"binary_parameters": false}, want: false},
		{name: "explicit true overrides env", env: "false", raw: map[string]any{"binary_parameters": true}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PGBINARYPARAMETERS", tt.env)
			d := schema.TestResourceDataRaw(t, Provider().Schema, tt.raw)

			client, err := providerConfigure(d)
			if err != nil {
				t.Fatalf("providerConfigure: %v", err)
			}
			if got := client.(*Client).config.BinaryParameters; got != tt.want {
				t.Errorf("BinaryParameters = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestProviderConfigureMaxIdleConnections(t *testing.T) {
	tests := []struct {
		name string
		env  string
		raw  map[string]any
		want int
	}{
		{name: "default", want: 5},
		{name: "explicit zero", raw: map[string]any{"max_idle_connections": 0}, want: 0},
		{name: "explicit value", raw: map[string]any{"max_idle_connections": 10}, want: 10},
		{name: "env zero", env: "0", want: 0},
		{name: "env value", env: "4", want: 4},
		{name: "explicit zero overrides env", env: "4", raw: map[string]any{"max_idle_connections": 0}, want: 0},
		{name: "explicit value overrides env", env: "0", raw: map[string]any{"max_idle_connections": 3}, want: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PGMAXIDLECONNECTIONS", tt.env)
			d := schema.TestResourceDataRaw(t, Provider().Schema, tt.raw)

			client, err := providerConfigure(d)
			if err != nil {
				t.Fatalf("providerConfigure: %v", err)
			}
			if got := client.(*Client).config.MaxIdleConns; got != tt.want {
				t.Errorf("MaxIdleConns = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestProviderMaxIdleConnectionsEnvDefault(t *testing.T) {
	s := Provider().Schema["max_idle_connections"]

	t.Setenv("PGMAXIDLECONNECTIONS", "")
	if v, err := s.DefaultValue(); err != nil || v != defaultProviderMaxIdleConnections {
		t.Errorf("without PGMAXIDLECONNECTIONS: DefaultValue() = %v, %v; want %d", v, err, defaultProviderMaxIdleConnections)
	}

	t.Setenv("PGMAXIDLECONNECTIONS", "4")
	if v, err := s.DefaultValue(); err != nil || v != "4" {
		t.Errorf("with PGMAXIDLECONNECTIONS=4: DefaultValue() = %#v, %v; want \"4\"", v, err)
	}
}

// TestGetRDSAuthTokenUsesRegionWithProfile checks that aws_rds_iam_region is
// used to sign the token whether or not aws_rds_iam_profile is set (#195). The token
// is presigned locally from static credentials, so nothing goes on the wire.
func TestGetRDSAuthTokenUsesRegionWithProfile(t *testing.T) {
	dir := t.TempDir()
	configFile := filepath.Join(dir, "config")
	credsFile := filepath.Join(dir, "credentials")
	if err := os.WriteFile(configFile, []byte("[profile p]\n\n[profile q]\nregion = eu-west-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credsFile, []byte(
		"[p]\naws_access_key_id = AKIDPROFILEP\naws_secret_access_key = secret\n\n"+
			"[q]\naws_access_key_id = AKIDPROFILEQ\naws_secret_access_key = secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		profile string
		region  string
		envKey  string
		wantKey string
	}{
		{name: "profile without region", profile: "p", region: "ap-southeast-1", wantKey: "AKIDPROFILEP"},
		{name: "region overrides profile region", profile: "q", region: "ap-southeast-1", wantKey: "AKIDPROFILEQ"},
		{name: "region without profile", region: "ap-southeast-1", envKey: "AKIDENV", wantKey: "AKIDENV"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AWS_CONFIG_FILE", configFile)
			t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credsFile)
			t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
			for _, k := range []string{
				"AWS_REGION", "AWS_DEFAULT_REGION", "AWS_PROFILE", "AWS_DEFAULT_PROFILE",
				"AWS_SESSION_TOKEN", "AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE",
				"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI",
			} {
				t.Setenv(k, "")
			}
			t.Setenv("AWS_ACCESS_KEY_ID", tc.envKey)
			t.Setenv("AWS_SECRET_ACCESS_KEY", "")
			if tc.envKey != "" {
				t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
			}

			token, _, err := newRDSAuthTokenFetcher(tc.region, tc.profile, "", "iam_user", "db.example.com", 5432).fetch(context.Background())
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			_, rawQuery, ok := strings.Cut(token, "?")
			if !ok {
				t.Fatalf("token has no query: %q", token)
			}
			query, err := url.ParseQuery(rawQuery)
			if err != nil {
				t.Fatalf("parse token query: %v", err)
			}
			// AKID/date/region/service/aws4_request
			scope := strings.Split(query.Get("X-Amz-Credential"), "/")
			if len(scope) != 5 {
				t.Fatalf("unexpected credential scope %q", query.Get("X-Amz-Credential"))
			}
			if scope[0] != tc.wantKey {
				t.Errorf("access key = %q, want %q", scope[0], tc.wantKey)
			}
			if scope[2] != tc.region {
				t.Errorf("signing region = %q, want %q", scope[2], tc.region)
			}
		})
	}
}
