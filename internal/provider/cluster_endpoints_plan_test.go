package provider

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
	"google.golang.org/protobuf/types/known/timestamppb"

	serverv1 "github.com/relay-sh/relay-go/gen/relay/server/v1"
	"github.com/relay-sh/relay-go/relay"
)

type endpointCluster struct {
	addr    string
	name    string
	private bool
	config  func(f *fakeServer, count int, extra string) string
}

var endpointClusters = map[string]endpointCluster{
	"postgresql": {
		addr: postgresAddr, name: "billing-restored", private: true,
		config: func(f *fakeServer, count int, extra string) string { return postgresRestoreConfig(f, "", extra, count) },
	},
	"valkey": {
		addr: valkeyAddr, name: "sessions", private: true,
		config: func(f *fakeServer, count int, extra string) string {
			return valkeyConfig(f, extra+valkeyGroup("cache", count, "8Gi", ""))
		},
	},
	"documentdb": {
		addr: documentDBAddr, name: "docs",
		config: func(f *fakeServer, count int, extra string) string {
			return documentDBRestoreConfig(f, "", extra, count)
		},
	},
}

func publishStatus(f *fakeServer, created time.Time) {
	f.set(func() {
		for _, db := range f.databases {
			db.ManagedBy = ""
			db.Status.CreatedAt = timestamppb.New(created)
			if db.GetSpec().GetEngine() != engineDocumentDB {
				db.Status.PrivateEndpoints = []*serverv1.PublicEndpoint{{Role: "rw", Host: db.GetName() + ".private", Port: db.GetStatus().GetEndpoint().GetPort()}}
			}
		}
	})
}

func TestClusterEndpointsKnownOnMetadataUpdate(t *testing.T) {
	created := time.Date(2026, 10, 29, 1, 34, 54, 0, time.UTC)
	for engine, c := range endpointClusters {
		t.Run(engine, func(t *testing.T) {
			f := startFakeServer(t)
			host := c.name + ".public"
			known := []plancheck.PlanCheck{
				plancheck.ExpectResourceAction(c.addr, plancheck.ResourceActionUpdate),
				plancheck.ExpectKnownValue(c.addr, tfjsonpath.New("managed_by"), knownvalue.StringExact("terraform")),
				plancheck.ExpectKnownValue(c.addr, tfjsonpath.New("endpoint_host"), knownvalue.StringExact(host)),
				plancheck.ExpectKnownValue(c.addr, tfjsonpath.New("public_endpoints").AtSliceIndex(0).AtMapKey("host"), knownvalue.StringExact(host)),
				plancheck.ExpectKnownValue(c.addr, tfjsonpath.New("created_at"), knownvalue.StringExact(created.Format(time.RFC3339))),
				plancheck.ExpectUnknownValue(c.addr, tfjsonpath.New("updated_at")),
			}
			if c.private {
				known = append(known, plancheck.ExpectKnownValue(c.addr, tfjsonpath.New("private_endpoints").AtSliceIndex(0).AtMapKey("host"), knownvalue.NotNull()))
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(relay.Dial),
				Steps: []resource.TestStep{
					{Config: c.config(f, 1, "")},
					{
						PreConfig:        func() { publishStatus(f, created) },
						Config:           c.config(f, 1, ""),
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: known},
						Check:            resource.TestCheckResourceAttr(c.addr, "endpoint_host", host),
					},
					{
						PreConfig: func() { publishStatus(f, created) },
						Config:    c.config(f, 2, ""),
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction(c.addr, plancheck.ResourceActionUpdate),
							plancheck.ExpectUnknownValue(c.addr, tfjsonpath.New("endpoint_host")),
							plancheck.ExpectUnknownValue(c.addr, tfjsonpath.New("public_endpoints")),
							plancheck.ExpectKnownValue(c.addr, tfjsonpath.New("created_at"), knownvalue.StringExact(created.Format(time.RFC3339))),
						}},
					},
				},
			})
		})
	}
}

func TestClusterEndpointsKeptWhenPlatformMovesThemDuringMetadataUpdate(t *testing.T) {
	for engine, c := range endpointClusters {
		t.Run(engine, func(t *testing.T) {
			f := startFakeServer(t)
			host := c.name + ".public"
			moved := "moved-" + host
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(relay.Dial),
				Steps: []resource.TestStep{
					{Config: c.config(f, 1, "")},
					{
						PreConfig: func() {
							clearStoredManagedBy(f)
							f.set(func() {
								f.onMark = func(db *serverv1.Database) {
									db.Status.Endpoint.Host = moved
									db.Status.PublicEndpoints[0].Host = moved
								}
							})
						},
						Config: c.config(f, 1, ""),
						Check: resource.ComposeAggregateTestCheckFunc(
							resource.TestCheckResourceAttr(c.addr, "managed_by", "terraform"),
							resource.TestCheckResourceAttr(c.addr, "endpoint_host", host),
						),
					},
					{
						Config: c.config(f, 1, ""),
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
							plancheck.ExpectEmptyPlan(),
						}},
						Check: func(s *terraform.State) error {
							if got := s.RootModule().Resources[c.addr].Primary.Attributes["endpoint_host"]; got != moved {
								return fmt.Errorf("endpoint_host after refresh = %q, want %q", got, moved)
							}
							return nil
						},
					},
				},
			})
		})
	}
}

func TestClusterEndpointsWithUnknownMetadataOrReplace(t *testing.T) {
	for engine, c := range endpointClusters {
		t.Run(engine, func(t *testing.T) {
			f := startFakeServer(t)
			tag := "resource \"terraform_data\" \"tag\" {\n  input = \"pulumi\"\n}\n"
			renamed := strings.Replace(c.config(f, 1, ""), `"`+c.name+`"`, `"renamed"`, 1)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(relay.Dial),
				Steps: []resource.TestStep{
					{Config: c.config(f, 1, "")},
					{
						Config: tag + c.config(f, 1, "  managed_by = terraform_data.tag.output\n"),
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
							plancheck.ExpectUnknownValue(c.addr, tfjsonpath.New("managed_by")),
						}},
						Check: resource.TestCheckResourceAttr(c.addr, "managed_by", "pulumi"),
					},
					{
						Config: renamed,
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction(c.addr, plancheck.ResourceActionReplace),
							plancheck.ExpectUnknownValue(c.addr, tfjsonpath.New("endpoint_host")),
						}},
						Check: resource.TestCheckResourceAttr(c.addr, "endpoint_host", "renamed.public"),
					},
				},
			})
		})
	}
}
