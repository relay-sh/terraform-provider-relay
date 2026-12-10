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

type postgresqlClusterDataSource struct {
	client *client.Client
}

type postgresqlClusterDataModel struct {
	ID                 types.String `tfsdk:"id"`
	WorkspaceID        types.String `tfsdk:"workspace_id"`
	Name               types.String `tfsdk:"name"`
	Version            types.String `tfsdk:"version"`
	Phase              types.String `tfsdk:"phase"`
	DeletionProtection types.Bool   `tfsdk:"deletion_protection"`
	MaintenanceWindow  types.Object `tfsdk:"maintenance_window"`
	ManagedBy          types.String `tfsdk:"managed_by"`
	EndpointHost       types.String `tfsdk:"endpoint_host"`
	EndpointPort       types.Int64  `tfsdk:"endpoint_port"`
	SharedHost         types.String `tfsdk:"shared_host"`
	PublicEndpoints    types.List   `tfsdk:"public_endpoints"`
	PrivateEndpoints   types.List   `tfsdk:"private_endpoints"`
	Storage            types.Object `tfsdk:"storage"`
	StorageStatus      types.Object `tfsdk:"storage_status"`
	ReadyNodes         types.Int64  `tfsdk:"ready_nodes"`
	TotalNodes         types.Int64  `tfsdk:"total_nodes"`
	Distribution       types.Object `tfsdk:"distribution"`
	Regions            types.Set    `tfsdk:"regions"`
}

func newPostgreSQLClusterDataSource() datasource.DataSource {
	return &postgresqlClusterDataSource{}
}

func (d *postgresqlClusterDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_postgresql_cluster"
}

func (d *postgresqlClusterDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	endpoint := schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
		"role": schema.StringAttribute{Computed: true},
		"host": schema.StringAttribute{Computed: true},
		"port": schema.Int64Attribute{Computed: true},
	}}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Reads an existing managed PostgreSQL cluster in a workspace, by ID or by name.",
		Attributes: map[string]schema.Attribute{
			"workspace_id":        schema.StringAttribute{Required: true, MarkdownDescription: "Workspace to look in."},
			"id":                  schema.StringAttribute{Optional: true, Computed: true, MarkdownDescription: "Cluster ID."},
			"name":                schema.StringAttribute{Optional: true, Computed: true, MarkdownDescription: "Cluster name."},
			"version":             schema.StringAttribute{Computed: true},
			"phase":               schema.StringAttribute{Computed: true},
			"deletion_protection": schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether the platform refuses to delete the cluster."},
			"maintenance_window":  maintenanceWindowDataSourceAttribute(),
			"managed_by":          schema.StringAttribute{Computed: true, MarkdownDescription: "Owner tag, empty when unmanaged."},
			"endpoint_host":       schema.StringAttribute{Computed: true, MarkdownDescription: "Public read-write endpoint host. Empty until the platform publishes it."},
			"endpoint_port":       schema.Int64Attribute{Computed: true, MarkdownDescription: "Public read-write endpoint port."},
			"shared_host":         schema.StringAttribute{Computed: true, MarkdownDescription: "The previous shared read-write address of a database upgraded from the Free plan. It keeps working, but is never `endpoint_host`. Empty when there is no such alias."},
			"public_endpoints":    schema.ListNestedAttribute{Computed: true, NestedObject: endpoint},
			"private_endpoints":   schema.ListNestedAttribute{Computed: true, NestedObject: endpoint},
			"storage":             storageDataAttribute(),
			"storage_status":      storageStatusDataAttribute(),
			"ready_nodes":         schema.Int64Attribute{Computed: true},
			"total_nodes":         schema.Int64Attribute{Computed: true},
			"distribution":        distributionDataAttribute(),
			"regions":             regionsDataAttribute(),
		},
	}
}

func (d *postgresqlClusterDataSource) ConfigValidators(context.Context) []datasource.ConfigValidator {
	return exactlyOneOf("id", "name")
}

func (d *postgresqlClusterDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = clientFromProviderData(req.ProviderData, &resp.Diagnostics)
}

func (d *postgresqlClusterDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config postgresqlClusterDataModel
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
		found, err := findDatabaseByName(scoped, d.client, config.Name.ValueString(), enginePostgreSQL)
		if err != nil {
			resp.Diagnostics.AddError("Cannot list clusters", err.Error())
			return
		}
		db = found
	}
	if db == nil {
		resp.Diagnostics.AddError("Cluster not found", "No PostgreSQL cluster matches in the workspace.")
		return
	}

	spec, st := db.GetSpec(), db.GetStatus()
	endpointHost, endpointPort := primaryEndpointFromProto(st)
	state := postgresqlClusterDataModel{
		ID:                 types.StringValue(db.GetId()),
		WorkspaceID:        config.WorkspaceID,
		Name:               types.StringValue(db.GetName()),
		Version:            types.StringValue(spec.GetVersion()),
		Phase:              types.StringValue(st.GetPhase()),
		DeletionProtection: types.BoolValue(db.GetDeletionProtection()),
		MaintenanceWindow:  maintenanceWindowFromProto(spec.GetMaintenanceWindow()),
		ManagedBy:          types.StringValue(db.GetManagedBy()),
		EndpointHost:       endpointHost,
		EndpointPort:       endpointPort,
		SharedHost:         sharedHostFromProto(st.GetPublicEndpoints()),
		PublicEndpoints:    endpointsFromProto(st.GetPublicEndpoints()),
		PrivateEndpoints:   endpointsFromProto(st.GetPrivateEndpoints()),
		Storage:            storageFromProto(spec.GetStorage(), types.ObjectNull(storageAttrTypes)),
		StorageStatus:      storageStatusFromProto(st.GetStorage()),
		ReadyNodes:         types.Int64Value(int64(st.GetReadyNodes())),
		TotalNodes:         types.Int64Value(int64(st.GetTotalNodes())),
		Distribution:       distributionFromProto(spec.GetDistribution(), types.ObjectNull(distributionAttrTypes)),
		Regions:            regionsFromProto(st.GetRegions()),
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}
