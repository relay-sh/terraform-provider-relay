package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	serverv1 "github.com/relay-sh/relay-go/gen/relay/server/v1"
	"github.com/relay-sh/relay-go/relay"
)

func valkeyConfig(f *fakeServer, body string) string {
	return providerBlock(f) + fmt.Sprintf(`
resource "relay_valkey_cluster" "this" {
  workspace_id = %q
  name         = "sessions"
%s
}
`, dbWorkspace, body)
}

func valkeyGroup(label string, count int, size, autoscale string) string {
	storage := ""
	if size != "" || autoscale != "" {
		sizeLine := ""
		if size != "" {
			sizeLine = fmt.Sprintf("size = %q", size)
		}
		storage = fmt.Sprintf("\n  storage = {\n    %s%s\n  }\n", sizeLine, autoscale)
	}
	return storage + fmt.Sprintf(`
  nodes = {
    %s = {
      count  = %d
      cloud  = "aws"
      region = "us-east-1"
      tier   = "RC10"
      resources = {}
    }
  }
`, label, count)
}

func replicationConfig(f *fakeServer, version, storage, parameters, extra string) string {
	return valkeyConfig(f, fmt.Sprintf(`
  version    = %q
  parameters = %s
  keep_backups_on_destroy = true
%s%s`, version, parameters, valkeyGroup("cache", 2, storage, ""), extra))
}

func TestValkeyClusterResource_Lifecycle(t *testing.T) {
	f := startFakeServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		CheckDestroy:             noClustersLeft(f),
		Steps: []resource.TestStep{
			{
				Config: replicationConfig(f, "9.1", "8Gi", `{ "maxmemory-policy" = "allkeys-lru" }`, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "phase", "running"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "mode", "replication"),
					resource.TestCheckNoResourceAttr("relay_valkey_cluster.this", "shards"),
					resource.TestCheckNoResourceAttr("relay_valkey_cluster.this", "replicas_per_shard"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "nodes.cache.count", "2"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "nodes.cache.tier", "RC10"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "parameters.maxmemory-policy", "allkeys-lru"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "endpoint_host", "sessions.public"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "endpoint_port", "6379"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "ready_nodes", "1"),
					func(*terraform.State) error {
						calls := f.callsTo("CreateDatabase")
						if len(calls) != 1 || calls[0].workspace != dbWorkspace {
							return fmt.Errorf("create must be workspace-scoped: %+v", calls)
						}
						spec := f.lastDBCreate.GetSpec()
						n := spec.GetNodes()[0]
						switch {
						case spec.GetEngine() != "valkey":
							return fmt.Errorf("engine = %q", spec.GetEngine())
						case !spec.GetBackupsEnabled():
							return errors.New("backups must always be requested on")
						case spec.GetReplication() != nil || spec.GetPostgresql() != nil:
							return errors.New("PostgreSQL settings must not be sent for Valkey")
						case spec.GetValkey().GetMode() != "replication":
							return fmt.Errorf("mode must always be sent, got %q", spec.GetValkey().GetMode())
						case spec.GetPrimaryNodeGroup() != "cache" || n.GetName() != "cache" || n.GetRole() != "electable":
							return fmt.Errorf("the only group must be sent as the electable primary, got %q/%q/%q", spec.GetPrimaryNodeGroup(), n.GetName(), n.GetRole())
						case n.GetResources().GetCpu() != "" || n.GetResources().GetDiskType() != "":
							return fmt.Errorf("cpu and disk_type must not be sent, got %+v", n.GetResources())
						}
						return nil
					},
				),
			},
			{
				Config: replicationConfig(f, "9.1", "16Gi", `{}`, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "storage.size", "16Gi"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "parameters.%", "0"),
					func(*terraform.State) error {
						paths := f.lastDBUpdate.GetUpdateMask().GetPaths()
						if !slices.Equal(paths, []string{"storage", "valkey.parameters"}) {
							return fmt.Errorf("a storage and parameters change must not send the topology, got mask %v", paths)
						}
						if v := f.lastDBUpdate.GetSpec().GetValkey(); v.GetMode() != "replication" || v.GetParameters() != nil {
							return fmt.Errorf("an emptied parameters map must clear them and keep the mode, got %+v", v)
						}
						return nil
					},
				),
			},
			{
				Config: replicationConfig(f, "9.1", "16Gi", `{}`, `
  timeouts {
    update = "5m"
  }
`),
				Check: func(*terraform.State) error {
					if n := len(f.callsTo("UpdateDatabase")); n != 1 {
						return fmt.Errorf("a timeouts-only change must not call UpdateDatabase, got %d calls", n)
					}
					return nil
				},
			},
			{
				Config:      replicationConfig(f, "9.0", "16Gi", `{}`, ""),
				ExpectError: regexp.MustCompile("Version cannot change here"),
			},
			{
				Config: replicationConfig(f, "9.1", "4Gi", `{}`, ""),
				Check: func(*terraform.State) error {
					if n := len(f.callsTo("UpdateDatabase")); n != 1 {
						return fmt.Errorf("a storage below the current size must not call UpdateDatabase, got %d calls", n)
					}
					return nil
				},
			},
			{
				ResourceName: "relay_valkey_cluster.this",
				ImportState:  true,
				ImportStateIdFunc: func(s *terraform.State) (string, error) {
					return dbWorkspace + "/" + s.RootModule().Resources["relay_valkey_cluster.this"].Primary.ID, nil
				},
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"keep_backups_on_destroy", "timeouts"},
			},
		},
	})
}

func TestValkeyClusterResource_KeepsTheConfiguredParameterSpelling(t *testing.T) {
	f := startFakeServer(t)
	const upper = `{ "MaxMemory-Policy" = "allkeys-lru", "hash-max-ziplist-entries" = "512" }`
	const changed = `{ "MaxMemory-Policy" = "allkeys-lru", "hash-max-ziplist-entries" = "256" }`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		CheckDestroy:             noClustersLeft(f),
		Steps: []resource.TestStep{
			{
				Config: replicationConfig(f, "9.1", "8Gi", upper, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "parameters.MaxMemory-Policy", "allkeys-lru"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "parameters.hash-max-ziplist-entries", "512"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "parameters.%", "2"),
				),
			},
			{Config: replicationConfig(f, "9.1", "8Gi", upper, ""), PlanOnly: true},
			{
				Config: replicationConfig(f, "9.1", "8Gi", changed, ""),
				Check:  resource.TestCheckResourceAttr("relay_valkey_cluster.this", "parameters.hash-max-ziplist-entries", "256"),
			},
			{Config: replicationConfig(f, "9.1", "8Gi", changed, ""), PlanOnly: true},
		},
	})
}

func TestKeepConfiguredParameterNames(t *testing.T) {
	prior := func(m map[string]string) types.Map { return stringMapFromGo(m) }
	cases := map[string]struct {
		server map[string]string
		prior  types.Map
		want   map[string]string
	}{
		"null prior returns the server map": {
			server: map[string]string{"a": "1"}, prior: types.MapNull(types.StringType), want: map[string]string{"a": "1"},
		},
		"unknown prior returns the server map": {
			server: map[string]string{"a": "1"}, prior: types.MapUnknown(types.StringType), want: map[string]string{"a": "1"},
		},
		"exact match is kept": {
			server: map[string]string{"a": "1"}, prior: prior(map[string]string{"a": "1"}), want: map[string]string{"a": "1"},
		},
		"upper case spelling is kept": {
			server: map[string]string{"maxmemory-policy": "x"}, prior: prior(map[string]string{"MaxMemory-Policy": "x"}),
			want: map[string]string{"MaxMemory-Policy": "x"},
		},
		"alias with the same value is kept": {
			server: map[string]string{"new": "1"}, prior: prior(map[string]string{"old": "1"}), want: map[string]string{"old": "1"},
		},
		"alias with another value stays a diff": {
			server: map[string]string{"new": "2"}, prior: prior(map[string]string{"old": "1"}), want: map[string]string{"new": "2"},
		},
		"two candidates with the same value are not remapped": {
			server: map[string]string{"new": "1"}, prior: prior(map[string]string{"old1": "1", "old2": "1"}), want: map[string]string{"new": "1"},
		},
		"a prior key present in the response is not a candidate": {
			server: map[string]string{"a": "1", "new": "1"}, prior: prior(map[string]string{"a": "1", "old": "1"}),
			want: map[string]string{"a": "1", "old": "1"},
		},
		"a prior key is claimed once": {
			server: map[string]string{"n1": "1", "n2": "1"}, prior: prior(map[string]string{"old": "1"}),
			want: map[string]string{"old": "1", "n2": "1"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := keepConfiguredParameterNames(tc.server, tc.prior)
			if want := stringMapFromGo(tc.want); !got.Equal(want) {
				t.Errorf("got %v, want %v", got, want)
			}
		})
	}
}

func TestValkeyClusterResource_MinimalCluster(t *testing.T) {
	f := startFakeServer(t)
	config := valkeyConfig(f, valkeyGroup("cache", 1, "1Gi", ""))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "mode", "replication"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "parameters.%", "0"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "keep_backups_on_destroy", "false"),
				),
			},
			{Config: config, PlanOnly: true},
		},
	})
}

func clusterModeConfig(f *fakeServer, shards, replicas string, count int) string {
	return valkeyConfig(f, fmt.Sprintf(`
  mode   = "cluster"
  shards = %s
%s%s`, shards, replicas, valkeyGroup("shards", count, "4Gi", "")))
}

func TestValkeyClusterResource_ClusterMode(t *testing.T) {
	f := startFakeServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{
				Config: clusterModeConfig(f, "3", "  replicas_per_shard = 1", 6),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "mode", "cluster"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "shards", "3"),
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "replicas_per_shard", "1"),
					func(*terraform.State) error {
						if v := f.lastDBCreate.GetSpec().GetValkey(); v.GetMode() != "cluster" || v.GetShards() != 3 || v.GetReplicasPerShard() != 1 {
							return fmt.Errorf("valkey config = %+v", v)
						}
						return nil
					},
				),
			},
			{
				Config: clusterModeConfig(f, "4", "  replicas_per_shard = 1", 8),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("relay_valkey_cluster.this", plancheck.ResourceActionUpdate)},
				},
				Check: func(*terraform.State) error {
					if paths := f.lastDBUpdate.GetUpdateMask().GetPaths(); !slices.Equal(paths, []string{"nodes", "valkey"}) {
						return fmt.Errorf("a reshard must send nodes and valkey together, got %v", paths)
					}
					return nil
				},
			},
			{
				Config: clusterModeConfig(f, "4", "  replicas_per_shard = 0", 4),
				Check:  resource.TestCheckResourceAttr("relay_valkey_cluster.this", "replicas_per_shard", "0"),
			},
			{
				Config: clusterModeConfig(f, "4", "", 4),
				Check:  resource.TestCheckNoResourceAttr("relay_valkey_cluster.this", "replicas_per_shard"),
			},
			{Config: clusterModeConfig(f, "4", "", 4), PlanOnly: true},
		},
	})
}

func TestValkeyClusterResource_Replacements(t *testing.T) {
	f := startFakeServer(t)
	replaced := func(*terraform.State) error {
		if n := len(f.callsTo("CreateDatabase")); n != 2 {
			return fmt.Errorf("a replacement must create a new cluster, got %d creates", n)
		}
		return nil
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{Config: valkeyConfig(f, valkeyGroup("cache", 3, "1Gi", ""))},
			{
				Config: valkeyConfig(f, valkeyGroup("store", 3, "1Gi", "")),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("relay_valkey_cluster.this", plancheck.ResourceActionDestroyBeforeCreate)},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "nodes.store.count", "3"),
					replaced,
				),
			},
			{
				Config: clusterModeConfig(f, "3", "", 3),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("relay_valkey_cluster.this", plancheck.ResourceActionDestroyBeforeCreate)},
				},
			},
		},
	})
}

func TestValkeyClusterResource_StorageAutoscale(t *testing.T) {
	f := startFakeServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{Config: valkeyConfig(f, valkeyGroup("cache", 1, "4Gi", ""))},
			{
				Config: valkeyConfig(f, valkeyGroup("cache", 1, "4Gi", `
        autoscale = {
          enabled     = true
          max_storage = "40Gi"
        }`)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("relay_valkey_cluster.this", "storage.autoscale.enabled", "true"),
					func(*terraform.State) error {
						if sa := f.lastDBUpdate.GetSpec().GetStorage().GetAutoscale(); !sa.GetEnabled() || sa.GetMaxStorage() != "40Gi" {
							return fmt.Errorf("storage.autoscale must reach the platform enabled, got %+v", sa)
						}
						if paths := f.lastDBUpdate.GetUpdateMask().GetPaths(); !slices.Equal(paths, []string{"storage"}) {
							return fmt.Errorf("a storage-only change must send only the storage path, got %v", paths)
						}
						return nil
					},
				),
			},
			{
				PreConfig: func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					for _, db := range f.databases {
						db.Status.Storage = []*serverv1.NodeGroupStorage{{NodeGroup: "cache", Size: "6Gi"}}
					}
				},
				Config: valkeyConfig(f, valkeyGroup("cache", 1, "4Gi", `
        autoscale = {
          enabled     = true
          max_storage = "40Gi"
        }`)),
				Check: resource.TestCheckResourceAttr("relay_valkey_cluster.this", "storage_status.size", "6Gi"),
			},
		},
	})
}

func TestValkeyClusterResource_ConfigValidation(t *testing.T) {
	f := startFakeServer(t)
	two := `
  nodes = {
    a = {
      cloud     = "aws"
      region    = "us-east-1"
      tier      = "RC10"
      resources = {}
    }
    b = {
      cloud     = "aws"
      region    = "us-east-1"
      tier      = "RC10"
      resources = {}
    }
  }
`
	cases := map[string]struct {
		body string
		want string
	}{
		"shards in replication mode":   {"  shards = 3\n" + valkeyGroup("cache", 1, "1Gi", ""), `(?s)Only in cluster mode.*shards`},
		"replicas in replication mode": {"  replicas_per_shard = 1\n" + valkeyGroup("cache", 1, "1Gi", ""), `(?s)Only in cluster mode.*replicas_per_shard`},
		"cluster without shards":       {"  mode = \"cluster\"\n" + valkeyGroup("cache", 3, "1Gi", ""), "Missing shards"},
		"count off the shards":         {"  mode = \"cluster\"\n  shards = 3\n  replicas_per_shard = 1\n" + valkeyGroup("cache", 3, "1Gi", ""), `(?s)Count does not match the shards.*= 6 nodes.*asks for 3`},
		"default count off the shards": {`
  mode   = "cluster"
  shards = 3
  nodes = {
    cache = {
      cloud     = "aws"
      region    = "us-east-1"
      tier      = "RC10"
      resources = {}
    }
  }
`, `(?s)Count does not match the shards.*asks for 1`},
		"unknown mode":          {"  mode = \"sentinel\"\n" + valkeyGroup("cache", 1, "1Gi", ""), "value must be one of"},
		"too few shards":        {"  mode = \"cluster\"\n  shards = 2\n" + valkeyGroup("cache", 2, "1Gi", ""), "between 3 and 100"},
		"two groups":            {two, "must contain at least 1 elements and at most 1"},
		"group name":            {valkeyGroup("Cache_1", 1, "1Gi", ""), "lowercase letters, digits and hyphens"},
		"autoscale without max": {valkeyGroup("cache", 1, "1Gi", "\n        autoscale = { enabled = true }"), "Missing max_storage"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(relay.Dial),
				Steps:                    []resource.TestStep{{Config: valkeyConfig(f, tc.body), ExpectError: regexp.MustCompile(tc.want)}},
			})
		})
	}
}

func TestValkeyClusterResource_UnknownValuesPlan(t *testing.T) {
	f := startFakeServer(t)
	cases := map[string]string{
		"mode": `
  mode = terraform_data.later.output == "x" ? "cluster" : "replication"
` + valkeyGroup("cache", 1, "1Gi", ""),
		"shards": `
  mode   = "cluster"
  shards = terraform_data.later.output == "x" ? 4 : 3
` + valkeyGroup("cache", 3, "1Gi", ""),
		"nodes": `
  nodes = terraform_data.later.output == "x" ? {} : {
    cache = {
      cloud     = "aws"
      region    = "us-east-1"
      tier      = "RC10"
      resources = {}
    }
  }
`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(relay.Dial),
				Steps: []resource.TestStep{{
					Config:             "resource \"terraform_data\" \"later\" {\n  input = \"y\"\n}\n" + valkeyConfig(f, body),
					PlanOnly:           true,
					ExpectNonEmptyPlan: true,
				}},
			})
		})
	}
}

func TestValkeyClusterResource_ProvisioningOutcomes(t *testing.T) {
	cases := map[string]struct {
		prep  func(f *fakeServer)
		extra string
		want  string
	}{
		"create rejected": {func(f *fakeServer) {
			f.failWith("CreateDatabase", status.Error(codes.PermissionDenied, "Valkey is not enabled"))
		}, "", "Cannot create cluster"},
		"provisioning failed": {func(f *fakeServer) { f.failProvision = "no capacity" }, "", `(?s)did not become ready.*no capacity`},
		"timeout": {func(f *fakeServer) { f.stuck = true }, `
  timeouts {
    create = "30ms"
  }
`, `(?s)did not become ready.*timed out`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := startFakeServer(t)
			tc.prep(f)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(relay.Dial),
				Steps: []resource.TestStep{{
					Config:      replicationConfig(f, "9.1", "8Gi", `{}`, tc.extra),
					ExpectError: regexp.MustCompile(tc.want),
				}, {
					PreConfig: func() {
						f.mu.Lock()
						defer f.mu.Unlock()
						f.stuck, f.failProvision, f.errs = false, "", map[string]error{}
					},
					Config: providerBlock(f),
				}},
			})
		})
	}
}

func TestValkeyClusterResource_DriftAndFailures(t *testing.T) {
	f := startFakeServer(t)
	unavailable := status.Error(codes.Unavailable, "down")
	clearAll := func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.errs, f.failProvision, f.failDeletion, f.stuck = map[string]error{}, "", "", false
	}
	cfg := replicationConfig(f, "9.1", "8Gi", `{}`, "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					for _, db := range f.databases {
						db.Status.Phase = "deleting"
					}
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				PreConfig: func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					for id := range f.databases {
						delete(f.databases, id)
					}
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{Config: cfg},
			{
				PreConfig:   func() { f.failWith("GetDatabase", unavailable) },
				Config:      cfg,
				ExpectError: regexp.MustCompile("Cannot read cluster"),
			},
			{
				PreConfig: func() {
					clearAll()
					f.failWith("UpdateDatabase", unavailable)
				},
				Config:      replicationConfig(f, "9.1", "9Gi", `{}`, ""),
				ExpectError: regexp.MustCompile("Cannot update cluster"),
			},
			{
				PreConfig: func() {
					clearAll()
					f.set(func() { f.failProvision = "resize failed" })
				},
				Config:      replicationConfig(f, "9.1", "10Gi", `{}`, ""),
				ExpectError: regexp.MustCompile(`(?s)did not settle after update.*resize failed`),
			},
			{
				PreConfig: func() {
					clearAll()
					f.failAfter("GetDatabase", 1, status.Error(codes.PermissionDenied, "denied"))
				},
				Config:      replicationConfig(f, "9.1", "11Gi", `{}`, ""),
				ExpectError: regexp.MustCompile(`did not settle after update`),
			},
			{
				PreConfig: func() {
					clearAll()
					f.mu.Lock()
					defer f.mu.Unlock()
					for _, db := range f.databases {
						db.Status.Phase = "running"
					}
					f.errs["DeleteDatabase"] = unavailable
				},
				Config:      providerBlock(f),
				ExpectError: regexp.MustCompile("Cannot delete cluster"),
			},
			{
				PreConfig: func() {
					clearAll()
					f.set(func() { f.failDeletion = "finalizer stuck" })
				},
				Config:      providerBlock(f),
				ExpectError: regexp.MustCompile(`(?s)was not deleted.*finalizer stuck`),
			},
			{
				PreConfig: func() {
					clearAll()
					f.failWith("DeleteDatabase", status.Error(codes.NotFound, "gone"))
				},
				Config: providerBlock(f),
			},
		},
	})
}

func TestValkeyClusterResource_DeleteTimeoutAndImportErrors(t *testing.T) {
	f := startFakeServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{Config: replicationConfig(f, "9.1", "8Gi", `{}`, `
  timeouts {
    delete = "30ms"
  }
`)},
			{
				ResourceName:  "relay_valkey_cluster.this",
				ImportState:   true,
				ImportStateId: "missing-slash",
				ExpectError:   regexp.MustCompile("Invalid import ID"),
			},
			{
				PreConfig:   func() { f.set(func() { f.stuck = true }) },
				Config:      providerBlock(f),
				ExpectError: regexp.MustCompile(`(?s)was not deleted.*timed out`),
			},
			{
				PreConfig: func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					f.stuck = false
					f.failWhileDeleting = status.Error(codes.Internal, "down")
					for _, db := range f.databases {
						db.Status.Phase = "running"
					}
				},
				Config:      providerBlock(f),
				ExpectError: regexp.MustCompile(`(?s)was not deleted.*down`),
			},
			{
				PreConfig: func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					f.failWhileDeleting = nil
					for id := range f.databases {
						delete(f.databases, id)
					}
				},
				Config: providerBlock(f),
			},
		},
	})
}

func TestValkeyClusterFromProtoDefaultsTheMode(t *testing.T) {
	db := &serverv1.Database{Id: "db-1", Spec: &serverv1.DatabaseSpec{Engine: "valkey"}, Status: &serverv1.DatabaseStatus{}}
	got := valkeyClusterFromProto(db, valkeyClusterModel{ReplicasPerShard: types.Int64Null()})
	if got.Mode.ValueString() != "replication" || !got.Shards.IsNull() {
		t.Errorf("a spec without a valkey config reads as replication mode, got %v shards %v", got.Mode, got.Shards)
	}
}

func TestFakeServerRejectsWhatThePlatformRejectsForValkey(t *testing.T) {
	group := func(count int32) []*serverv1.NodeSpec {
		return []*serverv1.NodeSpec{{Name: "cache", Role: "electable", Count: count, Cloud: "aws", Region: "us-east-1"}}
	}
	cases := map[string]*serverv1.DatabaseSpec{
		"replication tuning": {Engine: "valkey", PrimaryNodeGroup: "cache", Nodes: group(1), Replication: &serverv1.Replication{Mode: "async"}},
		"two groups": {Engine: "valkey", PrimaryNodeGroup: "a", Nodes: []*serverv1.NodeSpec{
			{Name: "a", Role: "electable", Count: 1}, {Name: "b", Role: "electable", Count: 1},
		}},
		"shards in replication mode": {Engine: "valkey", PrimaryNodeGroup: "cache", Nodes: group(1), Valkey: &serverv1.ValkeyConfig{Mode: "replication", Shards: 3}},
		"count off the shards":       {Engine: "valkey", PrimaryNodeGroup: "cache", Nodes: group(4), Valkey: &serverv1.ValkeyConfig{Mode: "cluster", Shards: 3}},
		"no mode":                    {Engine: "valkey", PrimaryNodeGroup: "cache", Nodes: group(1)},
	}
	for name, spec := range cases {
		t.Run(name, func(t *testing.T) {
			f := startFakeServer(t)
			if _, err := f.CreateDatabase(t.Context(), &serverv1.CreateDatabaseRequest{Name: "sessions", Spec: spec}); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("got %v, want InvalidArgument", err)
			}
		})
	}
}

func TestValkeyClusterDataSource(t *testing.T) {
	f := startFakeServer(t)
	f.databases["db-pg"] = &serverv1.Database{
		Id: "db-pg", Name: "sessions", WorkspaceId: dbWorkspace,
		Spec:   &serverv1.DatabaseSpec{Engine: "postgresql"},
		Status: &serverv1.DatabaseStatus{Phase: "running"},
	}
	f.databases["db-cache"] = &serverv1.Database{
		Id: "db-cache", Name: "sessions", WorkspaceId: dbWorkspace,
		Spec: &serverv1.DatabaseSpec{
			Engine: "valkey", Version: "9.1",
			Valkey: &serverv1.ValkeyConfig{Mode: "cluster", Shards: 3, ReplicasPerShard: 1, Parameters: map[string]string{"maxmemory-policy": "allkeys-lru"}},
			Nodes: []*serverv1.NodeSpec{{
				Name: "main", Count: 6, Cloud: "aws", Region: "us-east-1", Tier: "RC10",
				Resources:   &serverv1.ResourceRequirements{Cpu: "1", Memory: "2Gi"},
				Autoscaling: &serverv1.ComputeAutoscaling{Enabled: true, MinTier: "RC5", MaxTier: "RC20"},
			}},
			Storage: &serverv1.ClusterStorage{
				Size:      "10Gi",
				Autoscale: &serverv1.StorageAutoscale{Enabled: true, ThresholdPercent: 80, IncreasePercent: 20, MaxStorage: "50Gi"},
			},
		},
		Status: &serverv1.DatabaseStatus{
			Phase: "running", TotalNodes: 6, ReadyNodes: 6, Endpoint: &serverv1.Endpoint{Host: "cache.db", Port: 6379},
			Compute: []*serverv1.NodeGroupCompute{{NodeGroup: "main", Tier: "RC20", SpecTier: "RC10"}},
		},
		DeletionProtection: true,
	}
	f.databases["db-plain"] = &serverv1.Database{
		Id: "db-plain", Name: "plain", WorkspaceId: dbWorkspace,
		Spec:   &serverv1.DatabaseSpec{Engine: "valkey", Version: "9.1", Nodes: []*serverv1.NodeSpec{{Name: "main", Count: 2}}},
		Status: &serverv1.DatabaseStatus{Phase: "running"},
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{{
			Config: providerBlock(f) + fmt.Sprintf(`
data "relay_valkey_cluster" "by_name" {
  workspace_id = %[1]q
  name         = "sessions"
}

data "relay_valkey_cluster" "by_id" {
  workspace_id = %[1]q
  id           = "db-plain"
}
`, dbWorkspace),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_name", "id", "db-cache"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_name", "mode", "cluster"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_name", "deletion_protection", "true"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_id", "deletion_protection", "false"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_name", "shards", "3"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_name", "replicas_per_shard", "1"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_name", "parameters.maxmemory-policy", "allkeys-lru"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_name", "nodes.main.tier", "RC10"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_name", "nodes.main.current_tier", "RC20"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_name", "nodes.main.autoscaling.max_tier", "RC20"),
				resource.TestCheckNoResourceAttr("data.relay_valkey_cluster.by_id", "nodes.main.autoscaling"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_name", "storage.autoscale.max_storage", "50Gi"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_name", "endpoint_port", "6379"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_name", "ready_nodes", "6"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_id", "name", "plain"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_id", "mode", "replication"),
				resource.TestCheckNoResourceAttr("data.relay_valkey_cluster.by_id", "shards"),
				resource.TestCheckResourceAttr("data.relay_valkey_cluster.by_name", "storage.size", "10Gi"),
				resource.TestCheckNoResourceAttr("data.relay_valkey_cluster.by_id", "storage"),
			),
		}},
	})
}

func TestValkeyClusterDataSource_Errors(t *testing.T) {
	unavailable := status.Error(codes.Unavailable, "down")
	cases := map[string]struct {
		body   string
		method string
		err    error
		want   string
	}{
		"missing by name": {`name = "nope"`, "", nil, "Cluster not found"},
		"missing by id":   {`id = "nope"`, "", nil, "Cluster not found"},
		"other engine":    {`id = "db-pg"`, "", nil, "Cluster not found"},
		"list failure":    {`name = "x"`, "ListDatabases", unavailable, "Cannot list clusters"},
		"get failure":     {`id = "x"`, "GetDatabase", unavailable, "Cannot read cluster"},
		"both keys":       {"id = \"a\"\n  name = \"b\"", "", nil, "Invalid Attribute Combination"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := startFakeServer(t)
			f.databases["db-pg"] = &serverv1.Database{Id: "db-pg", Name: "pg", WorkspaceId: dbWorkspace, Spec: &serverv1.DatabaseSpec{Engine: "postgresql"}, Status: &serverv1.DatabaseStatus{Phase: "running"}}
			if tc.method != "" {
				f.failWith(tc.method, tc.err)
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(relay.Dial),
				Steps: []resource.TestStep{{
					Config:      providerBlock(f) + fmt.Sprintf("data \"relay_valkey_cluster\" \"x\" {\n  workspace_id = %q\n  %s\n}\n", dbWorkspace, tc.body),
					ExpectError: regexp.MustCompile(tc.want),
				}},
			})
		})
	}
}

func TestValkeyClusterResource_ImportRejectsOtherEngine(t *testing.T) {
	f := startFakeServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{Config: replicationConfig(f, "9.1", "8Gi", `{}`, "")},
			{
				PreConfig: func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					f.databases["db-other"] = &serverv1.Database{
						Id: "db-other", Name: "other", WorkspaceId: dbWorkspace,
						Spec:   &serverv1.DatabaseSpec{Engine: "postgresql"},
						Status: &serverv1.DatabaseStatus{Phase: "running"},
					}
				},
				ResourceName:  "relay_valkey_cluster.this",
				ImportState:   true,
				ImportStateId: dbWorkspace + "/db-other",
				ExpectError:   regexp.MustCompile(`(?s)is a postgresql cluster.*relay_postgresql_cluster`),
			},
		},
	})
}

func TestValkeyClusterResource_StorageRaisedByThePlatform(t *testing.T) {
	f := startFakeServer(t)
	f.valkeyFloor = "6Gi"
	const storage = "relay_valkey_cluster.this"
	autoscale := `
        autoscale = {
          enabled     = true
          max_storage = "4Gi"
        }`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{
				Config: valkeyConfig(f, valkeyGroup("cache", 1, "2Gi", autoscale)),
				Check:  resource.TestCheckResourceAttr(storage, "storage.size", "2Gi"),
			},
			{
				RefreshState: true,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(storage, "storage.size", "6Gi"),
					resource.TestCheckResourceAttr(storage, "storage.autoscale.max_storage", "6Gi"),
				),
			},
			{
				Config:   valkeyConfig(f, valkeyGroup("cache", 1, "2Gi", autoscale)),
				PlanOnly: true,
			},
			{
				Config: valkeyConfig(f, valkeyGroup("cache", 1, "6144Mi", `
        autoscale = {
          enabled     = true
          max_storage = "6144Mi"
        }`)),
				Check: func(*terraform.State) error {
					if n := len(f.callsTo("UpdateDatabase")); n != 0 {
						return fmt.Errorf("the same size in another unit must not call UpdateDatabase, got %d calls", n)
					}
					return nil
				},
			},
			{
				Config: strings.Replace(valkeyConfig(f, valkeyGroup("cache", 1, "2Gi", autoscale)), "name         = \"sessions\"", "name         = \"sessions\"\n  parameters   = { maxmemory-policy = \"allkeys-lru\" }", 1),
				Check: func(*terraform.State) error {
					if n := len(f.callsTo("UpdateDatabase")); n != 1 {
						return fmt.Errorf("a parameters change must call UpdateDatabase once, got %d calls", n)
					}
					up := f.lastDBUpdate
					if st := up.GetSpec().GetStorage().GetSize(); st != "6Gi" {
						return fmt.Errorf("the update must carry the platform's storage, got %q", st)
					}
					if p := up.GetSpec().GetValkey().GetParameters()["maxmemory-policy"]; p != "allkeys-lru" {
						return fmt.Errorf("the parameter must be applied, got %q", p)
					}
					if paths := up.GetUpdateMask().GetPaths(); slices.Contains(paths, "nodes") || slices.Contains(paths, "storage") {
						return fmt.Errorf("nodes and storage must not be in the update mask, got %v", paths)
					}
					return nil
				},
			},
			{
				Config: valkeyConfig(f, valkeyGroup("cache", 1, "8Gi", `
        autoscale = {
          enabled     = true
          max_storage = "20Gi"
        }`)),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(storage, "storage.size", "8Gi"),
					resource.TestCheckResourceAttr(storage, "storage.autoscale.max_storage", "20Gi"),
				),
			},
		},
	})
}

func TestValkeyClusterResource_OmittedStorageFollowsThePlatform(t *testing.T) {
	f := startFakeServer(t)
	f.valkeyFloor = "6Gi"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{
				Config: valkeyConfig(f, valkeyGroup("cache", 1, "", "")),
				Check:  resource.TestCheckResourceAttr("relay_valkey_cluster.this", "storage.size", "6Gi"),
			},
			{
				Config: valkeyConfig(f, valkeyGroup("cache", 1, "", "")),
				Check: func(*terraform.State) error {
					if n := len(f.callsTo("UpdateDatabase")); n != 0 {
						return fmt.Errorf("an unchanged config must not call UpdateDatabase, got %d calls", n)
					}
					return nil
				},
			},
		},
	})
}

func clusterStorage(size types.String, autoscale types.Object) types.Object {
	return types.ObjectValueMust(storageAttrTypes, map[string]attr.Value{"size": size, "autoscale": autoscale})
}

func enabledAutoscale(limit types.String) types.Object {
	return types.ObjectValueMust(storageAutoscaleAttrTypes, map[string]attr.Value{
		"enabled": types.BoolValue(true), "threshold_percent": types.Int64Value(80),
		"increase_percent": types.Int64Value(20), "max_storage": limit,
	})
}

func TestKeepPlannedStorage(t *testing.T) {
	null := types.ObjectNull(storageAutoscaleAttrTypes)
	state := clusterStorage(types.StringValue("6Gi"), enabledAutoscale(types.StringValue("6Gi")))
	cases := map[string]struct {
		state, plan types.Object
		size, limit string
	}{
		"configured values stay": {state, clusterStorage(types.StringValue("2Gi"), enabledAutoscale(types.StringValue("4Gi"))), "2Gi", "4Gi"},
		"unknown size":           {state, clusterStorage(types.StringUnknown(), enabledAutoscale(types.StringValue("4Gi"))), "6Gi", "4Gi"},
		"null size":              {state, clusterStorage(types.StringNull(), enabledAutoscale(types.StringUnknown())), "6Gi", "6Gi"},
		"no autoscale in state":  {clusterStorage(types.StringValue("6Gi"), null), clusterStorage(types.StringValue("2Gi"), enabledAutoscale(types.StringValue("4Gi"))), "2Gi", ""},
		"no autoscale planned":   {state, clusterStorage(types.StringValue("2Gi"), null), "2Gi", "6Gi"},
	}
	for name, c := range cases {
		got := keepPlannedStorage(c.state, c.plan)
		if size := storageSizeOf(got).ValueString(); size != c.size {
			t.Errorf("%s: size = %q, want %q", name, size, c.size)
		}
		if limit := maxStorageOf(storageAutoscaleOf(got)).ValueString(); limit != c.limit {
			t.Errorf("%s: max_storage = %q, want %q", name, limit, c.limit)
		}
	}
}

func TestKeepRaisedMaxStorage(t *testing.T) {
	res := func(storage string, limit types.String) types.Object {
		return clusterStorage(types.StringValue(storage), enabledAutoscale(limit))
	}
	null := clusterStorage(types.StringValue("6Gi"), types.ObjectNull(storageAutoscaleAttrTypes))
	raised := res("6Gi", types.StringValue("6Gi"))
	cases := map[string]struct {
		planned, current types.Object
		want             string
	}{
		"below the volume":       {res("6Gi", types.StringValue("4Gi")), raised, "6Gi"},
		"at the volume":          {res("6Gi", types.StringValue("6Gi")), raised, "6Gi"},
		"same size other unit":   {res("6Gi", types.StringValue("6144Mi")), raised, "6Gi"},
		"lowered to the volume":  {res("6Gi", types.StringValue("6Gi")), res("6Gi", types.StringValue("40Gi")), ""},
		"unparsable ceiling":     {res("6Gi", types.StringValue("lots")), raised, ""},
		"unknown ceiling":        {res("6Gi", types.StringUnknown()), raised, ""},
		"no ceiling configured":  {null, raised, ""},
		"no ceiling in state":    {res("6Gi", types.StringValue("4Gi")), null, ""},
		"state below the volume": {res("6Gi", types.StringValue("4Gi")), res("6Gi", types.StringValue("5Gi")), ""},
	}
	for name, c := range cases {
		got := keepRaisedMaxStorage(c.planned, c.current)
		if c.want == "" && !got.IsNull() || c.want != "" && maxStorageOf(got).ValueString() != c.want {
			t.Errorf("%s: got %v, want %q", name, got, c.want)
		}
	}
}

func TestSameSettingsCoversEveryConfigurableAttribute(t *testing.T) {
	var resp fwresource.SchemaResponse
	(&valkeyClusterResource{}).Schema(context.Background(), fwresource.SchemaRequest{}, &resp)
	covered := map[string]bool{
		"workspace_id": true, "name": true, "version": true, "mode": true, "shards": true, "replicas_per_shard": true,
		"nodes": true, "storage": true, "parameters": true, "keep_backups_on_destroy": true, "deletion_protection": true, "managed_by": true, "restore": true, "default_connections": true, "timeouts": true, "distribution": true, "maintenance_window": true,
	}
	for name, a := range resp.Schema.Attributes {
		if (a.IsRequired() || a.IsOptional()) && !covered[name] {
			t.Errorf("%s is configurable but sameSettings does not compare it", name)
		}
	}
	for name := range covered {
		if _, ok := resp.Schema.Attributes[name]; !ok && name != "timeouts" && name != "distribution" {
			t.Errorf("%s is listed as covered but is not in the schema", name)
		}
	}
}

func TestCompareQuantity(t *testing.T) {
	v := types.StringValue
	cases := []struct {
		a, b  types.String
		order int
		ok    bool
	}{
		{v("2Gi"), v("6Gi"), -1, true},
		{v("8Gi"), v("6Gi"), 1, true},
		{v("6144Mi"), v("6Gi"), 0, true},
		{v("lots"), v("6Gi"), 0, false},
		{types.StringNull(), v("6Gi"), 0, false},
		{v("6Gi"), types.StringUnknown(), 0, false},
	}
	for _, c := range cases {
		if order, ok := compareQuantity(c.a, c.b); order != c.order || ok != c.ok {
			t.Errorf("compareQuantity(%v, %v) = %d, %v", c.a, c.b, order, ok)
		}
	}
}

func TestValkeyClusterResource_TierChange(t *testing.T) {
	f := startFakeServer(t)
	group := func(tier string) string {
		return `
  nodes = {
    cache = {
      cloud     = "aws"
      region    = "us-east-1"
      tier      = "` + tier + `"
      resources = {}
    }
  }
`
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{
				Config: valkeyConfig(f, group("RC5")),
				Check:  resource.TestCheckResourceAttr(valkeyAddr, "nodes.cache.resources.memory", "512Mi"),
			},
			{
				Config: valkeyConfig(f, group("RC10")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(valkeyAddr, "nodes.cache.resources.cpu", "500m"),
					resource.TestCheckResourceAttr(valkeyAddr, "nodes.cache.resources.memory", "2Gi"),
				),
			},
		},
	})
}

func TestValkeyClusterResource_UpdateWaitsForTheChangeToApply(t *testing.T) {
	cases := map[string]struct {
		setup func(f *fakeServer)
		want  string
	}{
		"settles": {},
		"backup does not block": {setup: func(f *fakeServer) {
			f.afterUpdate = func(db *serverv1.Database) { db.Status.ActiveOps = []*serverv1.ActiveOp{{Type: "backup"}} }
		}},
		"operator never catches up": {setup: func(f *fakeServer) {
			f.afterUpdate = func(db *serverv1.Database) { db.Status.ActiveOps = []*serverv1.ActiveOp{{Type: "RollingRestart"}} }
		}, want: "Cluster did not settle after update"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := startFakeServer(t)
			step2 := resource.TestStep{
				Config: valkeyConfig(f, valkeyGroup("cache", 2, "8Gi", "")+"\n  timeouts {\n    update = \"2s\"\n  }\n"),
				PreConfig: func() {
					if tc.setup != nil {
						f.set(func() { tc.setup(f) })
					}
				},
				Check: func(*terraform.State) error {
					f.mu.Lock()
					defer f.mu.Unlock()
					for _, db := range f.databases {
						if slices.ContainsFunc(db.GetStatus().GetActiveOps(), func(op *serverv1.ActiveOp) bool { return op.GetType() == "reconciling" }) {
							return errors.New("the apply returned while the change was still reconciling")
						}
					}
					return nil
				},
			}
			if tc.want != "" {
				step2.Check, step2.ExpectError = nil, regexp.MustCompile(tc.want)
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(relay.Dial),
				Steps: []resource.TestStep{
					{Config: valkeyConfig(f, valkeyGroup("cache", 1, "8Gi", "")+"\n  timeouts {\n    update = \"2s\"\n  }\n")},
					step2,
				},
			})
		})
	}
}

func TestChanging(t *testing.T) {
	cases := map[string]struct {
		ops  []*serverv1.ActiveOp
		want bool
	}{
		"none":        {nil, false},
		"backup":      {[]*serverv1.ActiveOp{{Type: "backup"}}, false},
		"wal warning": {[]*serverv1.ActiveOp{{Type: "wal_archiving_failed"}}, false},
		"window wait": {[]*serverv1.ActiveOp{{Type: "maintenance_window_pending"}}, false},
		"reconciling": {[]*serverv1.ActiveOp{{Type: "backup"}, {Type: "reconciling"}}, true},
		"rolling":     {[]*serverv1.ActiveOp{{Type: "RollingRestart"}}, true},
	}
	for name, tc := range cases {
		if got := changing(&serverv1.DatabaseStatus{ActiveOps: tc.ops}); got != tc.want {
			t.Errorf("%s: changing = %v, want %v", name, got, tc.want)
		}
	}
}

func TestValkeyClusterResource_UnknownConfigPlansAnUpdate(t *testing.T) {
	f := startFakeServer(t)
	unknown := valkeyConfig(f, `
  parameters = { "maxmemory-policy" = terraform_data.policy.output }
`+valkeyGroup("cache", 1, "", "")) + `
resource "terraform_data" "policy" {
  input = "allkeys-lru"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{Config: valkeyConfig(f, valkeyGroup("cache", 1, "", ""))},
			{Config: unknown, PlanOnly: true, ExpectNonEmptyPlan: true},
		},
	})
}

func valkeyComputeConfig(f *fakeServer, tier, parameters, autoscaling string) string {
	return valkeyConfig(f, fmt.Sprintf(`
  parameters = %s
  nodes = {
    cache = {
      cloud     = "aws"
      region    = "us-east-1"
      tier      = %q
      resources = {}
      %s
    }
  }
`, parameters, tier, autoscaling))
}

func TestValkeyClusterResource_ComputeAutoscaling(t *testing.T) {
	f := startFakeServer(t)
	const addr = "relay_valkey_cluster.this"
	on := `autoscaling = {
        enabled  = true
        min_tier = "RC5"
        max_tier = "RC20"
        rules    = [{ metric = "valkey.memory", scale_up_above = 85, scale_down_below = 40 }]
        respect_maintenance_window = true
      }`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{
				Config: valkeyComputeConfig(f, "RC10", `{}`, on),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "nodes.cache.autoscaling.rules.0.metric", "valkey.memory"),
					resource.TestCheckResourceAttr(addr, "nodes.cache.autoscaling.respect_maintenance_window", "true"),
					resource.TestCheckNoResourceAttr(addr, "nodes.cache.autoscaling.scale_up_window"),
					resource.TestCheckResourceAttr(addr, "nodes.cache.current_tier", "RC10"),
				),
			},
			{
				PreConfig: func() { moveTier(f, "cache", "RC20") },
				Config:    valkeyComputeConfig(f, "RC10", `{}`, on),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "nodes.cache.tier", "RC10"),
					resource.TestCheckResourceAttr(addr, "nodes.cache.current_tier", "RC20"),
					func(*terraform.State) error {
						if n := len(f.callsTo("UpdateDatabase")); n != 0 {
							return fmt.Errorf("a tier the autoscaler moved must not plan an update, got %d calls", n)
						}
						return nil
					},
				),
			},
			{
				PreConfig: func() {
					f.set(func() {
						f.afterUpdate = func(db *serverv1.Database) {
							for _, c := range db.Status.Compute {
								c.Tier = "RC5"
							}
						}
					})
				},
				Config: valkeyComputeConfig(f, "RC10", `{ "maxmemory-policy" = "allkeys-lru" }`, on),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "nodes.cache.current_tier", "RC5"),
					func(*terraform.State) error {
						if paths := lastUpdateMask(f); !slices.Equal(paths, []string{"valkey.parameters"}) {
							return fmt.Errorf("a parameters-only change must not send nodes, got %v", paths)
						}
						return nil
					},
				),
			},
			{
				PreConfig: func() { f.set(func() { f.afterUpdate = nil }) },
				Config:    valkeyComputeConfig(f, "RC20", `{ "maxmemory-policy" = "allkeys-lru" }`, on),
				Check:     resource.TestCheckResourceAttr(addr, "nodes.cache.current_tier", "RC20"),
			},
			{
				Config:      valkeyComputeConfig(f, "RC20", `{ "maxmemory-policy" = "allkeys-lru" }`, `autoscaling = { enabled = true }`),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile("Missing max_tier"),
			},
			{
				Config: valkeyComputeConfig(f, "RC20", `{ "maxmemory-policy" = "allkeys-lru" }`, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(addr, "nodes.cache.autoscaling"),
					resource.TestCheckNoResourceAttr(addr, "nodes.cache.current_tier"),
					func(*terraform.State) error {
						if a := f.lastDBUpdate.GetSpec().GetNodes()[0].GetAutoscaling(); a == nil || a.GetEnabled() {
							return fmt.Errorf("removing the block must disable autoscaling explicitly, got %+v", a)
						}
						return nil
					},
				),
			},
		},
	})
}
