package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	serverv1 "github.com/relay-sh/relay-go/gen/relay/server/v1"
	"github.com/relay-sh/relay-go/relay"

	"github.com/relay-sh/terraform-provider-relay/internal/client"
)

type valkeyClusterDataSource struct {
	client *client.Client
}

type valkeyClusterDataModel struct {
	ID                 types.String                    `tfsdk:"id"`
	WorkspaceID        types.String                    `tfsdk:"workspace_id"`
	Name               types.String                    `tfsdk:"name"`
	Version            types.String                    `tfsdk:"version"`
	Mode               types.String                    `tfsdk:"mode"`
	Shards             types.Int64                     `tfsdk:"shards"`
	ReplicasPerShard   types.Int64                     `tfsdk:"replicas_per_shard"`
	Nodes              map[string]valkeyNodeGroupModel `tfsdk:"nodes"`
	Distribution       types.Object                    `tfsdk:"distribution"`
	Parameters         types.Map                       `tfsdk:"parameters"`
	Phase              types.String                    `tfsdk:"phase"`
	DeletionProtection types.Bool                      `tfsdk:"deletion_protection"`
	MaintenanceWindow  types.Object                    `tfsdk:"maintenance_window"`
	ManagedBy          types.String                    `tfsdk:"managed_by"`
	EndpointHost       types.String                    `tfsdk:"endpoint_host"`
	EndpointPort       types.Int64                     `tfsdk:"endpoint_port"`
	PublicEndpoints    types.List                      `tfsdk:"public_endpoints"`
	PrivateEndpoints   types.List                      `tfsdk:"private_endpoints"`
	Storage            types.Object                    `tfsdk:"storage"`
	StorageStatus      types.Object                    `tfsdk:"storage_status"`
	ReadyNodes         types.Int64                     `tfsdk:"ready_nodes"`
	TotalNodes         types.Int64                     `tfsdk:"total_nodes"`
	Regions            types.Set                       `tfsdk:"regions"`
}

func newValkeyClusterDataSource() datasource.DataSource {
	return &valkeyClusterDataSource{}
}

func (d *valkeyClusterDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_valkey_cluster"
}

func (d *valkeyClusterDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	endpoint := schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
		"role": schema.StringAttribute{Computed: true},
		"host": schema.StringAttribute{Computed: true},
		"port": schema.Int64Attribute{Computed: true},
	}}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Reads an existing managed Valkey cluster in a workspace, by ID or by name.",
		Attributes: map[string]schema.Attribute{
			"workspace_id":       schema.StringAttribute{Required: true, MarkdownDescription: "Workspace to look in."},
			"id":                 schema.StringAttribute{Optional: true, Computed: true, MarkdownDescription: "Cluster ID."},
			"name":               schema.StringAttribute{Optional: true, Computed: true, MarkdownDescription: "Cluster name."},
			"version":            schema.StringAttribute{Computed: true},
			"mode":               schema.StringAttribute{Computed: true, MarkdownDescription: "`replication` or `cluster`."},
			"shards":             schema.Int64Attribute{Computed: true, MarkdownDescription: "Primaries the keyspace is split across. Null in `replication` mode."},
			"replicas_per_shard": schema.Int64Attribute{Computed: true, MarkdownDescription: "Replicas behind each shard's primary. Null in `replication` mode."},
			"nodes": schema.MapNestedAttribute{
				Computed: true,
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"count":  schema.Int64Attribute{Computed: true},
					"cloud":  schema.StringAttribute{Computed: true},
					"region": schema.StringAttribute{Computed: true},
					"tier":   schema.StringAttribute{Computed: true},
					"resources": schema.SingleNestedAttribute{
						Computed: true,
						Attributes: map[string]schema.Attribute{
							"cpu":    schema.StringAttribute{Computed: true},
							"memory": schema.StringAttribute{Computed: true},
						},
					},
					"autoscaling":  computeAutoscalingDataAttribute(),
					"current_tier": schema.StringAttribute{Computed: true, MarkdownDescription: "Tier the group runs at after autoscaling moved it. Null while autoscaling is off."},
				}},
				MarkdownDescription: "The cluster's node group, keyed by its label.",
			},
			"distribution":        distributionDataAttribute(),
			"parameters":          schema.MapAttribute{ElementType: types.StringType, Computed: true, MarkdownDescription: "Valkey settings."},
			"phase":               schema.StringAttribute{Computed: true},
			"deletion_protection": schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether the platform refuses to delete the cluster."},
			"maintenance_window":  maintenanceWindowDataSourceAttribute(),
			"managed_by":          schema.StringAttribute{Computed: true, MarkdownDescription: "Owner tag, empty when unmanaged."},
			"endpoint_host":       schema.StringAttribute{Computed: true, MarkdownDescription: "Public read-write endpoint host. Empty until the platform publishes it."},
			"endpoint_port":       schema.Int64Attribute{Computed: true, MarkdownDescription: "Public read-write endpoint port."},
			"public_endpoints":    schema.ListNestedAttribute{Computed: true, NestedObject: endpoint},
			"private_endpoints":   schema.ListNestedAttribute{Computed: true, NestedObject: endpoint},
			"storage":             storageDataAttribute(),
			"storage_status":      storageStatusDataAttribute(),
			"ready_nodes":         schema.Int64Attribute{Computed: true},
			"total_nodes":         schema.Int64Attribute{Computed: true},
			"regions":             regionsDataAttribute(),
		},
	}
}

func (d *valkeyClusterDataSource) ConfigValidators(context.Context) []datasource.ConfigValidator {
	return exactlyOneOf("id", "name")
}

func (d *valkeyClusterDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = clientFromProviderData(req.ProviderData, &resp.Diagnostics)
}

func (d *valkeyClusterDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config valkeyClusterDataModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	scoped := d.client.Workspace(ctx, config.WorkspaceID.ValueString())

	var db *serverv1.Database
	if !config.ID.IsNull() {
		out, err := d.client.API.GetDatabase(scoped, &serverv1.GetDatabaseRequest{Id: config.ID.ValueString()})
		if err != nil && !relay.IsNotFound(err) {
			resp.Diagnostics.AddError("Cannot read cluster", err.Error())
			return
		}
		db = out.GetDatabase()
	} else {
		found, err := findDatabaseByName(scoped, d.client, config.Name.ValueString(), engineValkey)
		if err != nil {
			resp.Diagnostics.AddError("Cannot list clusters", err.Error())
			return
		}
		db = found
	}
	if db.GetSpec().GetEngine() != engineValkey {
		resp.Diagnostics.AddError("Cluster not found", "No Valkey cluster matches in the workspace.")
		return
	}

	full := valkeyClusterFromProto(db, valkeyClusterModel{WorkspaceID: config.WorkspaceID, ReplicasPerShard: types.Int64Value(0)})
	state := valkeyClusterDataModel{
		ID:                 full.ID,
		WorkspaceID:        full.WorkspaceID,
		Name:               full.Name,
		Version:            full.Version,
		Mode:               full.Mode,
		Shards:             full.Shards,
		ReplicasPerShard:   full.ReplicasPerShard,
		Nodes:              full.Nodes,
		Distribution:       full.Distribution,
		Parameters:         full.Parameters,
		Phase:              full.Phase,
		DeletionProtection: full.DeletionProtection,
		MaintenanceWindow:  full.MaintenanceWindow,
		ManagedBy:          full.ManagedBy,
		EndpointHost:       full.EndpointHost,
		EndpointPort:       full.EndpointPort,
		PublicEndpoints:    full.PublicEndpoints,
		PrivateEndpoints:   full.PrivateEndpoints,
		Storage:            full.Storage,
		StorageStatus:      full.StorageStatus,
		ReadyNodes:         full.ReadyNodes,
		TotalNodes:         full.TotalNodes,
		Regions:            full.Regions,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}
