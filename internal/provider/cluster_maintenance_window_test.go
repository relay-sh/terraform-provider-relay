package provider

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	serverv1 "github.com/relay-sh/relay-go/gen/relay/server/v1"
	"github.com/relay-sh/relay-go/relay"
)

type windowedCluster struct {
	addr, kind   string
	config       func(f *fakeServer, extra string) string
	importIgnore []string
}

var windowedClusters = map[string]windowedCluster{
	"postgresql": {
		addr: postgresAddr, kind: "relay_postgresql_cluster",
		config:       func(f *fakeServer, extra string) string { return postgresRestoreConfig(f, "", extra, 1) },
		importIgnore: []string{"keep_backups_on_destroy", "timeouts", "nodes"},
	},
	"valkey": {
		addr: valkeyAddr, kind: "relay_valkey_cluster",
		config: func(f *fakeServer, extra string) string {
			return valkeyConfig(f, extra+valkeyGroup("cache", 1, "8Gi", ""))
		},
		importIgnore: []string{"keep_backups_on_destroy", "timeouts"},
	},
	"documentdb": {
		addr: documentDBAddr, kind: "relay_documentdb_cluster",
		config:       func(f *fakeServer, extra string) string { return documentDBCluster(f, "17", "", extra) },
		importIgnore: []string{"timeouts"},
	},
}

func windowBlock(day string, hour int, rest string) string {
	return fmt.Sprintf("  maintenance_window = {\n    day_of_week = %q\n    start_hour  = %d\n%s  }\n", day, hour, rest)
}

func windowDataSource(c windowedCluster) string {
	return fmt.Sprintf(`
data %q "read" {
  workspace_id = %q
  id           = %s.id
}
`, c.kind, dbWorkspace, c.addr)
}

func sentWindow(got func(*fakeServer) *serverv1.MaintenanceWindow, f *fakeServer, want *serverv1.MaintenanceWindow) resource.TestCheckFunc {
	return func(*terraform.State) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if w := got(f); !proto.Equal(w, want) {
			return fmt.Errorf("maintenance window sent = %v, want %v", w, want)
		}
		return nil
	}
}

func createdWindow(f *fakeServer) *serverv1.MaintenanceWindow {
	return f.lastDBCreate.GetSpec().GetMaintenanceWindow()
}

func updatedWindow(f *fakeServer) *serverv1.MaintenanceWindow {
	return f.lastDBUpdate.GetSpec().GetMaintenanceWindow()
}

func windowMaskOnly(f *fakeServer) resource.TestCheckFunc {
	return func(*terraform.State) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if paths := f.lastDBUpdate.GetUpdateMask().GetPaths(); !slices.Equal(paths, []string{"maintenance_window"}) {
			return fmt.Errorf("update mask = %v, want only maintenance_window", paths)
		}
		return nil
	}
}

func TestClusterMaintenanceWindow(t *testing.T) {
	for engine, c := range windowedClusters {
		t.Run(engine, func(t *testing.T) {
			f := startFakeServer(t)
			sunday := windowBlock("sunday", 3, "")
			saturday := windowBlock("saturday", 22, "    start_minute     = 30\n    duration_minutes = 120\n")
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(relay.Dial),
				Steps: []resource.TestStep{
					{
						Config: c.config(f, sunday) + windowDataSource(c),
						Check: resource.ComposeAggregateTestCheckFunc(
							resource.TestCheckResourceAttr(c.addr, "maintenance_window.day_of_week", "sunday"),
							resource.TestCheckResourceAttr(c.addr, "maintenance_window.start_hour", "3"),
							resource.TestCheckResourceAttr(c.addr, "maintenance_window.start_minute", "0"),
							resource.TestCheckResourceAttr(c.addr, "maintenance_window.duration_minutes", "60"),
							resource.TestCheckResourceAttr("data."+c.kind+".read", "maintenance_window.day_of_week", "sunday"),
							resource.TestCheckResourceAttr("data."+c.kind+".read", "maintenance_window.duration_minutes", "60"),
							sentWindow(createdWindow, f, &serverv1.MaintenanceWindow{DayOfWeek: 0, StartHour: 3, DurationMinutes: 60}),
						),
					},
					{
						Config: c.config(f, saturday),
						Check: resource.ComposeAggregateTestCheckFunc(
							resource.TestCheckResourceAttr(c.addr, "maintenance_window.day_of_week", "saturday"),
							resource.TestCheckResourceAttr(c.addr, "maintenance_window.start_minute", "30"),
							resource.TestCheckResourceAttr(c.addr, "maintenance_window.duration_minutes", "120"),
							windowMaskOnly(f),
							sentWindow(updatedWindow, f, &serverv1.MaintenanceWindow{DayOfWeek: 6, StartHour: 22, StartMinute: 30, DurationMinutes: 120}),
						),
					},
					{
						ResourceName: c.addr,
						ImportState:  true,
						ImportStateIdFunc: func(s *terraform.State) (string, error) {
							return dbWorkspace + "/" + s.RootModule().Resources[c.addr].Primary.ID, nil
						},
						ImportStateVerify:       true,
						ImportStateVerifyIgnore: c.importIgnore,
					},
					{
						Config: c.config(f, "") + windowDataSource(c),
						Check: resource.ComposeAggregateTestCheckFunc(
							resource.TestCheckNoResourceAttr(c.addr, "maintenance_window.day_of_week"),
							resource.TestCheckNoResourceAttr("data."+c.kind+".read", "maintenance_window.day_of_week"),
							windowMaskOnly(f),
							sentWindow(updatedWindow, f, nil),
						),
					},
					{
						PreConfig: func() {
							f.failWith("UpdateDatabase", status.Error(codes.FailedPrecondition, "The maintenance window is not enabled for this organization"))
						},
						Config:      c.config(f, sunday),
						ExpectError: regexp.MustCompile(`maintenance window is not\s+enabled\s+for\s+this\s+organization`),
					},
				},
			})
		})
	}
}

func TestClusterMaintenanceWindow_Validation(t *testing.T) {
	f := startFakeServer(t)
	for name, tc := range map[string]struct{ block, want string }{
		"unknown day":    {windowBlock("sun", 3, ""), "day_of_week value must be one of"},
		"hour":           {windowBlock("sunday", 24, ""), "start_hour value must be between 0 and 23"},
		"minute":         {windowBlock("sunday", 3, "    start_minute = 60\n"), "start_minute value must be between 0 and 59"},
		"short duration": {windowBlock("sunday", 3, "    duration_minutes = 10\n"), "duration_minutes value must be between 30 and\\s+480"},
		"long duration":  {windowBlock("sunday", 3, "    duration_minutes = 481\n"), "duration_minutes value must be between 30 and\\s+480"},
		"missing hour":   {"  maintenance_window = { day_of_week = \"sunday\" }\n", "Inappropriate value for attribute \"maintenance_window\""},
	} {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(relay.Dial),
				Steps: []resource.TestStep{{
					Config:      windowedClusters["postgresql"].config(f, tc.block),
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(strings.ReplaceAll(tc.want, " ", `\s+`)),
				}},
			})
		})
	}
}

func TestPostgreSQLClusterResource_RestoreAppliesTheMaintenanceWindow(t *testing.T) {
	f := startFakeServer(t)
	seedSources(f, postgresSource("db-src", "17"))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{{
			Config: postgresRestoreConfig(f, restoreBlock("db-src", ""), "  version = \"17\"\n"+windowBlock("monday", 4, ""), 1),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(postgresAddr, "maintenance_window.day_of_week", "monday"),
				windowMaskOnly(f),
				sentWindow(updatedWindow, f, &serverv1.MaintenanceWindow{DayOfWeek: 1, StartHour: 4, DurationMinutes: 60}),
			),
		}},
	})
}

func TestClusterEndpointsKnownOnMaintenanceWindowUpdate(t *testing.T) {
	for engine, c := range endpointClusters {
		t.Run(engine, func(t *testing.T) {
			f := startFakeServer(t)
			host := c.name + ".public"
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(relay.Dial),
				Steps: []resource.TestStep{
					{Config: c.config(f, 1, "")},
					{
						PreConfig: func() { publishStatus(f, time.Date(2026, 10, 29, 1, 34, 54, 0, time.UTC)) },
						Config:    c.config(f, 1, windowBlock("sunday", 3, "")),
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction(c.addr, plancheck.ResourceActionUpdate),
							plancheck.ExpectKnownValue(c.addr, tfjsonpath.New("endpoint_host"), knownvalue.StringExact(host)),
							plancheck.ExpectKnownValue(c.addr, tfjsonpath.New("public_endpoints").AtSliceIndex(0).AtMapKey("host"), knownvalue.StringExact(host)),
						}},
						Check: resource.ComposeAggregateTestCheckFunc(
							resource.TestCheckResourceAttr(c.addr, "endpoint_host", host),
							resource.TestCheckResourceAttr(c.addr, "maintenance_window.day_of_week", "sunday"),
							windowMaskOnly(f),
						),
					},
				},
			})
		})
	}
}

func TestClusterApplyDoesNotWaitForTheMaintenanceWindow(t *testing.T) {
	f := startFakeServer(t)
	c := windowedClusters["postgresql"]
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(relay.Dial),
		Steps: []resource.TestStep{
			{Config: c.config(f, windowBlock("sunday", 3, ""))},
			{
				PreConfig: func() {
					f.set(func() {
						f.afterUpdate = func(db *serverv1.Database) {
							db.Status.ActiveOps = append(db.Status.ActiveOps, &serverv1.ActiveOp{Type: "maintenance_window_pending", Resource: "maintenance-window"})
						}
					})
				},
				Config: c.config(f, windowBlock("sunday", 3, "")+"  parameters = { shared_buffers = \"256MB\" }\n"),
				Check:  resource.TestCheckResourceAttr(c.addr, "parameters.shared_buffers", "256MB"),
			},
		},
	})
}
