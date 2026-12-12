package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	serverv1 "github.com/relay-sh/relay-go/gen/relay/server/v1"
	"github.com/relay-sh/relay-go/relay"
)

const connWorkspace = "ws-conn"

func connectionConfig(f *fakeServer, name, body string) string {
	return providerBlock(f) + fmt.Sprintf(`
resource "relay_connection" "this" {
  workspace_id = %q
  name         = %q
  engine       = "postgres"
  host         = "db.internal:5432"
  agent_pool   = "default"
%s
}
`, connWorkspace, name, body)
}

func TestConnectionResource_ManagedByIsConfigurable(t *testing.T) {
	f := startFakeServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{
				Config: connectionConfig(f, "pg", `  managed_by = "pulumi"`),
				Check:  resource.TestCheckResourceAttr("relay_connection.this", "managed_by", "pulumi"),
			},
			{
				Config: connectionConfig(f, "pg", `  managed_by = "crossplane"`),
				Check:  resource.TestCheckResourceAttr("relay_connection.this", "managed_by", "crossplane"),
			},
		},
	})
}

const fullConnectionBody = `
  user                = "app"
  password            = "first"
  credential_source   = "vault"
  database            = "app"
  listen              = "127.0.0.1:5433"
  managed_database_id = "db-1"
  redact_enabled      = true
  audit_enabled       = false
  policy_fail_mode    = "open"
  tls_cert            = "CERT"
  tls_key             = "KEY"
  tls_ca              = "CA"
  host_tls_ca         = "HOSTCA"

  redact_rules = [
    { column_pattern = "email", strategy = "hash" },
    { column_pattern = "card", strategy = "partial", partial_show = 4 },
  ]
`

const trimmedConnectionBody = `
  user     = "app"
  password = "second"
  database = "app"
`

func noConnectionsLeft(f *fakeServer) resource.TestCheckFunc {
	return func(*terraform.State) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.connections) != 0 {
			return fmt.Errorf("connections left after destroy: %v", f.connections)
		}
		return nil
	}
}

func TestConnectionResource_Lifecycle(t *testing.T) {
	f := startFakeServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		CheckDestroy:             noConnectionsLeft(f),
		Steps: []resource.TestStep{
			{
				Config: connectionConfig(f, "pg", fullConnectionBody),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet("relay_connection.this", "id"),
					resource.TestCheckResourceAttr("relay_connection.this", "credential_source", "vault"),
					resource.TestCheckResourceAttr("relay_connection.this", "managed_database_id", "db-1"),
					resource.TestCheckResourceAttr("relay_connection.this", "redact_rules.#", "2"),
					resource.TestCheckResourceAttr("relay_connection.this", "redact_rules.0.partial_show", "0"),
					resource.TestCheckResourceAttr("relay_connection.this", "redact_rules.1.partial_show", "4"),
					resource.TestCheckResourceAttr("relay_connection.this", "audit_enabled", "false"),
					resource.TestCheckResourceAttr("relay_connection.this", "tls_key", "KEY"),
					resource.TestCheckResourceAttr("relay_connection.this", "host_tls_ca", "HOSTCA"),
					resource.TestCheckResourceAttr("relay_connection.this", "password_set", "true"),
					resource.TestCheckResourceAttr("relay_connection.this", "status", "unknown"),
					resource.TestCheckResourceAttr("relay_connection.this", "managed_by", "terraform"),
					func(*terraform.State) error {
						calls := f.callsTo("CreateConnection")
						if len(calls) != 1 || calls[0].workspace != connWorkspace || calls[0].org != testOrgID {
							return fmt.Errorf("create must be scoped to org and workspace: %+v", calls)
						}
						if !f.lastCreate.GetConnection().GetHostTls().GetEnabled() {
							return errors.New("upstream TLS must always be enabled")
						}
						return nil
					},
				),
			},
			{
				Config: connectionConfig(f, "pg", trimmedConnectionBody),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr("relay_connection.this", "redact_rules.#"),
					resource.TestCheckNoResourceAttr("relay_connection.this", "managed_database_id"),
					resource.TestCheckResourceAttr("relay_connection.this", "tls_cert", ""),
					resource.TestCheckResourceAttr("relay_connection.this", "credential_source", ""),
					func(*terraform.State) error {
						u := f.lastUpdate
						switch {
						case !u.GetClearRedactRules():
							return errors.New("removing redact_rules must clear them")
						case !u.GetClearManagedDatabaseId():
							return errors.New("removing managed_database_id must clear it")
						case u.Password == nil || u.GetPassword() != "second":
							return errors.New("a changed password must be sent")
						case !u.GetHostTls().GetEnabled():
							return errors.New("upstream TLS must stay enabled on update")
						}
						return nil
					},
				),
			},
			{
				Config: connectionConfig(f, "pg", trimmedConnectionBody+`  managed_database_id = "db-2"
`),
				Check: func(*terraform.State) error {
					u := f.lastUpdate
					if u.Password != nil {
						return errors.New("an unchanged password must not be resent")
					}
					if u.GetClearManagedDatabaseId() || u.GetManagedDatabaseId() != "db-2" {
						return fmt.Errorf("managed database update = %+v", u)
					}
					return nil
				},
			},
			{
				ResourceName:            "relay_connection.this",
				ImportState:             true,
				ImportStateId:           connWorkspace + "/pg",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"password", "host"},
			},
			{
				Config: connectionConfig(f, "pg-renamed", trimmedConnectionBody),
				Check: func(*terraform.State) error {
					if n := len(f.callsTo("CreateConnection")); n != 2 {
						return fmt.Errorf("a rename must replace the connection, got %d creates", n)
					}
					return nil
				},
			},
		},
	})
}

func TestConnectionResource_DriftAndFailures(t *testing.T) {
	f := startFakeServer(t)
	unavailable := status.Error(codes.Unavailable, "down")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{Config: connectionConfig(f, "pg", "")},
			{
				PreConfig: func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					for k := range f.connections {
						delete(f.connections, k)
					}
				},
				Config:             connectionConfig(f, "pg", ""),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{Config: connectionConfig(f, "pg", "")},
			{
				PreConfig:   func() { f.failWith("GetConnections", unavailable) },
				Config:      connectionConfig(f, "pg", ""),
				ExpectError: regexp.MustCompile("Cannot read connection"),
			},
			{
				PreConfig: func() {
					f.failWith("GetConnections", nil)
					f.failWith("UpdateConnection", unavailable)
				},
				Config:      connectionConfig(f, "pg", `  database = "other"`),
				ExpectError: regexp.MustCompile("Cannot update connection"),
			},
			{
				PreConfig: func() {
					f.failWith("UpdateConnection", nil)
					f.failWith("DeleteConnection", unavailable)
				},
				Config:      providerBlock(f),
				ExpectError: regexp.MustCompile("Cannot delete connection"),
			},
			{
				PreConfig: func() { f.failWith("DeleteConnection", status.Error(codes.NotFound, "gone")) },
				Config:    providerBlock(f),
			},
		},
	})
}

func TestConnectionResource_CreateAndImportErrors(t *testing.T) {
	f := startFakeServer(t)
	f.failWith("CreateConnection", status.Error(codes.InvalidArgument, `pool "default" does not exist`))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{
				Config:      connectionConfig(f, "pg", ""),
				ExpectError: regexp.MustCompile(`(?s)Cannot create connection.*does not exist`),
			},
			{
				PreConfig:     func() { f.failWith("CreateConnection", nil) },
				Config:        connectionConfig(f, "pg", ""),
				ResourceName:  "relay_connection.this",
				ImportState:   true,
				ImportStateId: "no-slash",
				ExpectError:   regexp.MustCompile("Invalid import ID"),
			},
		},
	})
}

func TestConnectionResource_EmptyRedactRulesStayEmpty(t *testing.T) {
	f := startFakeServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{{
			Config: connectionConfig(f, "pg", `  redact_rules = []`),
			Check:  resource.TestCheckResourceAttr("relay_connection.this", "redact_rules.#", "0"),
		}},
	})
}

func databaseUserConnectionConfig(f *fakeServer, name, body string) string {
	return providerBlock(f) + fmt.Sprintf(`
resource "relay_connection" "this" {
  workspace_id        = %q
  name                = %q
  engine              = "postgres"
  agent_pool          = "default"
  managed_database_id = "db-1"
  user                = "usr_account_rw"
  database            = "account"
%s
}
`, connWorkspace, name, body)
}

func TestConnectionResource_DatabaseUserConnection(t *testing.T) {
	f := startFakeServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		CheckDestroy:             noConnectionsLeft(f),
		Steps: []resource.TestStep{
			{
				Config: databaseUserConnectionConfig(f, "acct", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("relay_connection.this", "database_user", "usr_account_rw"),
					resource.TestCheckNoResourceAttr("relay_connection.this", "host"),
					resource.TestCheckResourceAttr("relay_connection.this", "credential_ref", "platform/usr_account_rw"),
					resource.TestCheckResourceAttr("relay_connection.this", "credential_source", "platform"),
					resource.TestCheckResourceAttr("relay_connection.this", "host_tls_ca", "PLATFORMCA"),
					resource.TestCheckResourceAttr("relay_connection.this", "tls_ca", "PLATFORMTLSCA"),
					func(*terraform.State) error {
						c := f.lastCreate.GetConnection()
						if c.Host != "" || c.HostTls != nil || c.Tls != nil || c.CredentialRef != "" || c.CredentialSource != "" || c.Password != "" {
							return fmt.Errorf("platform fields must not be sent: %+v", c)
						}
						return nil
					},
				),
			},
			{
				Config:   databaseUserConnectionConfig(f, "acct", ""),
				PlanOnly: true,
			},
			{
				Config: databaseUserConnectionConfig(f, "acct", `  audit_enabled = false`),
				Check: func(*terraform.State) error {
					u := f.lastUpdate
					if u.Host != nil || u.HostTls != nil || u.Tls != nil || u.CredentialRef != nil || u.CredentialSource != nil || u.Password != nil {
						return fmt.Errorf("platform fields must not be updated: %+v", u)
					}
					return nil
				},
			},
			{
				Config:   databaseUserConnectionConfig(f, "acct", `  audit_enabled = false`),
				PlanOnly: true,
			},
		},
	})
}

func TestConnectionResource_DatabaseUserConnectionRejectsPlatformFields(t *testing.T) {
	f := startFakeServer(t)
	cases := map[string]string{
		"credential_ref":    `  credential_ref = "x"`,
		"credential_source": `  credential_source = "x"`,
		"password":          `  password = "x"`,
		"tls_cert":          `  tls_cert = "x"`,
		"tls_key":           `  tls_key = "x"`,
		"tls_ca":            `  tls_ca = "x"`,
		"host_tls_ca":       `  host_tls_ca = "x"`,
	}
	steps := []resource.TestStep{}
	for name, body := range cases {
		steps = append(steps, resource.TestStep{
			Config:      databaseUserConnectionConfig(f, "acct", body),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(name + ` cannot be set on a connection created for a database user`),
		})
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: factories(relay.Dial), Steps: steps})
}

func TestConnectionResource_HostIsRequiredWithoutADatabaseUser(t *testing.T) {
	f := startFakeServer(t)
	noHost := func(body string) string {
		return providerBlock(f) + fmt.Sprintf(`
resource "relay_connection" "this" {
  workspace_id = %q
  name         = "acct"
  engine       = "postgres"
  agent_pool   = "default"
%s
}
`, connWorkspace, body)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{Config: noHost(""), PlanOnly: true, ExpectError: regexp.MustCompile("host is required unless managed_database_id and user are set")},
			{Config: noHost(`  managed_database_id = "db-1"`), PlanOnly: true, ExpectError: regexp.MustCompile("host is required unless")},
			{Config: noHost(`  user = "u"`), PlanOnly: true, ExpectError: regexp.MustCompile("host is required unless")},
		},
	})
}

func TestConnectionResource_ConfigWithUnknownValuesIsNotValidatedEarly(t *testing.T) {
	f := startFakeServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{{
			Config: providerBlock(f) + fmt.Sprintf(`
resource "terraform_data" "src" {
  input = "db-1"
}

resource "relay_connection" "this" {
  workspace_id        = %q
  name                = "acct"
  engine              = "postgres"
  agent_pool          = "default"
  managed_database_id = terraform_data.src.output
  user                = "usr_account_rw"
}
`, connWorkspace),
			Check: resource.TestCheckResourceAttr("relay_connection.this", "database_user", "usr_account_rw"),
		}},
	})
}

func TestConnectionModifyPlanWaitsForAnUnknownHostOrUser(t *testing.T) {
	ctx := context.Background()
	r := &connectionResource{}
	var schemaResp fwresource.SchemaResponse
	r.Schema(ctx, fwresource.SchemaRequest{}, &schemaResp)
	objType := schemaResp.Schema.Type().TerraformType(ctx).(tftypes.Object)
	value := func(set map[string]tftypes.Value) tftypes.Value {
		attrs := make(map[string]tftypes.Value, len(objType.AttributeTypes))
		for name, typ := range objType.AttributeTypes {
			attrs[name] = tftypes.NewValue(typ, nil)
		}
		for name, v := range set {
			attrs[name] = v
		}
		return tftypes.NewValue(objType, attrs)
	}
	unknown := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	state := value(map[string]tftypes.Value{
		"host":          tftypes.NewValue(tftypes.String, "db.internal:5432"),
		"user":          tftypes.NewValue(tftypes.String, "app"),
		"database_user": tftypes.NewValue(tftypes.String, "app"),
	})
	for name, plan := range map[string]tftypes.Value{
		"host": value(map[string]tftypes.Value{"host": unknown, "user": tftypes.NewValue(tftypes.String, "app")}),
		"user": value(map[string]tftypes.Value{"host": tftypes.NewValue(tftypes.String, "db.internal:5432"), "user": unknown}),
	} {
		req := fwresource.ModifyPlanRequest{
			Plan:  tfsdk.Plan{Schema: schemaResp.Schema, Raw: plan},
			State: tfsdk.State{Schema: schemaResp.Schema, Raw: state},
		}
		resp := fwresource.ModifyPlanResponse{Plan: req.Plan}
		r.ModifyPlan(ctx, req, &resp)
		if len(resp.RequiresReplace) != 0 || resp.Diagnostics.HasError() || !resp.Plan.Raw.Equal(plan) {
			t.Errorf("unknown %s: the plan must wait for the value, got replace %v, diagnostics %v", name, resp.RequiresReplace, resp.Diagnostics)
		}
	}
}

const iamAuthBody = `
  user = "app"
  iam_auth = {
    provider = "aws"
    region   = "us-east-1"
    role_arn = "arn:aws:iam::123456789012:role/relay-agent"
  }
`

func TestConnectionResource_IAMAuthLifecycle(t *testing.T) {
	f := startFakeServer(t)
	const addr = "relay_connection.this"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		CheckDestroy:             noConnectionsLeft(f),
		Steps: []resource.TestStep{
			{
				Config: connectionConfig(f, "pg", iamAuthBody),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "iam_auth.provider", "aws"),
					resource.TestCheckResourceAttr(addr, "iam_auth.region", "us-east-1"),
					resource.TestCheckResourceAttr(addr, "iam_auth.role_arn", "arn:aws:iam::123456789012:role/relay-agent"),
					resource.TestCheckResourceAttr(addr, "password_set", "false"),
					resource.TestCheckResourceAttr(addr, "credential_ref", ""),
					func(*terraform.State) error {
						c := f.lastCreate.GetConnection()
						iam := c.GetIamAuth()
						if iam.GetProvider() != "aws" || iam.GetRegion() != "us-east-1" || iam.GetRoleArn() != "arn:aws:iam::123456789012:role/relay-agent" {
							return fmt.Errorf("create iam_auth = %+v", iam)
						}
						if c.GetPassword() != "" || c.GetCredentialRef() != "" || c.GetCredentialSource() != "" {
							return fmt.Errorf("an IAM connection must not carry a credential: %+v", c)
						}
						return nil
					},
				),
			},
			{Config: connectionConfig(f, "pg", iamAuthBody), PlanOnly: true},
			{
				Config: connectionConfig(f, "pg", `
  user = "app"
  iam_auth = { provider = "aws" }
`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "iam_auth.provider", "aws"),
					resource.TestCheckNoResourceAttr(addr, "iam_auth.region"),
					resource.TestCheckNoResourceAttr(addr, "iam_auth.role_arn"),
					func(*terraform.State) error {
						u := f.lastUpdate
						if u.GetIamAuth().GetProvider() != "aws" || u.GetIamAuth().GetRegion() != "" {
							return fmt.Errorf("update iam_auth = %+v", u.GetIamAuth())
						}
						if u.Password != nil || u.CredentialRef != nil || u.CredentialSource != nil {
							return fmt.Errorf("an update that sets iam_auth must not send a credential: %+v", u)
						}
						return nil
					},
				),
			},
			{Config: connectionConfig(f, "pg", iamAuthBody)},
			{
				ResourceName:            addr,
				ImportState:             true,
				ImportStateId:           connWorkspace + "/pg",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"password"},
			},
			{
				Config: connectionConfig(f, "pg", `
  user     = "app"
  password = "secret"
`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(addr, "iam_auth"),
					resource.TestCheckResourceAttr(addr, "password_set", "true"),
					func(*terraform.State) error {
						u := f.lastUpdate
						if u.IamAuth == nil || u.GetIamAuth().GetProvider() != "" {
							return fmt.Errorf("dropping iam_auth must send an empty one, got %+v", u.IamAuth)
						}
						if u.Password == nil || u.GetPassword() != "secret" {
							return errors.New("the password must be sent in the same update")
						}
						return nil
					},
				),
			},
			{Config: connectionConfig(f, "pg", `
  user     = "app"
  password = "secret"
`), PlanOnly: true},
			{
				Config: connectionConfig(f, "pg", iamAuthBody),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "password_set", "false"),
					func(*terraform.State) error {
						if u := f.lastUpdate; u.Password != nil || u.GetIamAuth().GetProvider() != "aws" {
							return fmt.Errorf("switching to IAM must send iam_auth and no password: %+v", u)
						}
						return nil
					},
				),
			},
			{
				Config: connectionConfig(f, "pg", `  user = "app"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(addr, "iam_auth"),
					func(*terraform.State) error {
						if u := f.lastUpdate; u.IamAuth == nil || u.GetIamAuth().GetProvider() != "" {
							return fmt.Errorf("removing iam_auth must send an empty one, got %+v", u.IamAuth)
						}
						return nil
					},
				),
			},
			{Config: connectionConfig(f, "pg", `  user = "app"`), PlanOnly: true},
		},
	})
}

func TestConnectionResource_IAMAuthReplacesCredentialReference(t *testing.T) {
	f := startFakeServer(t)
	const addr = "relay_connection.this"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{
				Config: connectionConfig(f, "pg", `
  credential_ref    = "secret/data/orders#password"
  credential_source = "vault"
`),
				Check: resource.TestCheckResourceAttr(addr, "credential_ref", "secret/data/orders#password"),
			},
			{
				Config: connectionConfig(f, "pg", `  iam_auth = { provider = "aws" }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "credential_ref", ""),
					resource.TestCheckResourceAttr(addr, "credential_source", ""),
					resource.TestCheckResourceAttr(addr, "iam_auth.provider", "aws"),
				),
			},
			{Config: connectionConfig(f, "pg", `  iam_auth = { provider = "aws" }`), PlanOnly: true},
			{
				Config: connectionConfig(f, "pg", `  credential_ref = "secret/data/orders#password"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(addr, "iam_auth"),
					resource.TestCheckResourceAttr(addr, "credential_ref", "secret/data/orders#password"),
				),
			},
		},
	})
}

func TestConnectionResource_IAMAuthConfigValidation(t *testing.T) {
	f := startFakeServer(t)
	iam := `  iam_auth = { provider = "aws" }`
	cases := map[string]struct{ body, err string }{
		"password":          {iam + "\n  password = \"x\"", `(?s)iam_auth.*password`},
		"credential_ref":    {iam + "\n  credential_ref = \"x\"", `(?s)iam_auth.*credential_ref`},
		"credential_source": {iam + "\n  credential_source = \"x\"", `(?s)iam_auth.*credential_source`},
		"provider":          {`  iam_auth = { provider = "gcp" }`, `value must be one of`},
		"missing provider":  {`  iam_auth = {}`, `"provider" is\s+required`},
		"empty region":      {`  iam_auth = { provider = "aws", region = "" }`, `(?s)region.*at\s+least 1`},
		"empty role_arn":    {`  iam_auth = { provider = "aws", role_arn = "" }`, `(?s)role_arn.*at\s+least 1`},
	}
	steps := []resource.TestStep{}
	for _, c := range cases {
		steps = append(steps, resource.TestStep{Config: connectionConfig(f, "pg", c.body), PlanOnly: true, ExpectError: regexp.MustCompile(c.err)})
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: factories(relay.Dial), Steps: steps})
}

func TestConnectionResource_IAMAuthServerRefusals(t *testing.T) {
	f := startFakeServer(t)
	valkey := func(body string) string {
		return strings.Replace(connectionConfig(f, "pg", body), `engine       = "postgres"`, `engine       = "valkey"`, 1)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{
				Config:      valkey(`  iam_auth = { provider = "aws" }`),
				ExpectError: regexp.MustCompile(`(?s)Cannot create connection.*not available for engine\s+"valkey"`),
			},
			{
				Config:      databaseUserConnectionConfig(f, "acct", `  iam_auth = { provider = "aws" }`),
				ExpectError: regexp.MustCompile(`(?s)Cannot create connection.*managed\s+database`),
			},
			{
				Config:      connectionConfig(f, "pg", `  iam_auth = { provider = "aws", role_arn = "arn:aws:s3:::bucket" }`),
				ExpectError: regexp.MustCompile(`(?s)Cannot create connection.*not an IAM\s+role ARN`),
			},
			{Config: connectionConfig(f, "pg", `  iam_auth = { provider = "aws" }`)},
			{
				Config:      connectionConfig(f, "pg", `  iam_auth = { provider = "aws", region = "US EAST" }`),
				ExpectError: regexp.MustCompile(`(?s)Cannot update connection.*region\s+"US EAST" is\s+invalid`),
			},
		},
	})
}

func TestConnectionResource_IAMAuthReadsBackWhatTheAPIHolds(t *testing.T) {
	f := startFakeServer(t)
	const addr = "relay_connection.this"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{Config: connectionConfig(f, "pg", `  user = "app"`)},
			{
				PreConfig: func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					f.connections[connWorkspace+"/pg"].IamAuth = &serverv1.IAMAuth{Provider: "aws", Region: "eu-west-1"}
				},
				Config:             connectionConfig(f, "pg", `  user = "app"`),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: connectionConfig(f, "pg", `  user = "app"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(addr, "iam_auth"),
					func(*terraform.State) error {
						if u := f.lastUpdate; u.IamAuth == nil || u.GetIamAuth().GetProvider() != "" {
							return fmt.Errorf("drift must be cleared with an empty iam_auth, got %+v", u.IamAuth)
						}
						return nil
					},
				),
			},
		},
	})
}
