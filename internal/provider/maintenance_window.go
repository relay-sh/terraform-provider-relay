package provider

import (
	"slices"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	datasourceschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	serverv1 "github.com/relay-sh/relay-go/gen/relay/server/v1"
)

const maintenanceWindowRoot = "maintenance_window"

var (
	weekdays                   = []string{"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"}
	maintenanceWindowAttrTypes = map[string]attr.Type{
		"day_of_week":      types.StringType,
		"start_hour":       types.Int64Type,
		"start_minute":     types.Int64Type,
		"duration_minutes": types.Int64Type,
	}
)

const maintenanceWindowDescription = "Weekly slot, in UTC, for restarts. With a window, restarts for configuration changes and planned machine replacement wait for it; " +
	"without one they can happen at any time. A machine the cloud provider is retiring is replaced at once either way. " +
	"Removing the block clears the window. Setting one needs the maintenance window enabled for the organization."

func maintenanceWindowAttribute() schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Optional:            true,
		MarkdownDescription: maintenanceWindowDescription,
		Attributes: map[string]schema.Attribute{
			"day_of_week": schema.StringAttribute{
				Required:            true,
				Validators:          []validator.String{stringvalidator.OneOf(weekdays...)},
				MarkdownDescription: "Day the window opens, in UTC: `sunday` to `saturday`.",
			},
			"start_hour": schema.Int64Attribute{
				Required:            true,
				Validators:          []validator.Int64{int64validator.Between(0, 23)},
				MarkdownDescription: "Hour the window opens, 0-23 UTC.",
			},
			"start_minute": schema.Int64Attribute{
				Optional: true, Computed: true, Default: int64default.StaticInt64(0),
				Validators:          []validator.Int64{int64validator.Between(0, 59)},
				MarkdownDescription: "Minute the window opens, 0-59.",
			},
			"duration_minutes": schema.Int64Attribute{
				Optional: true, Computed: true, Default: int64default.StaticInt64(60),
				Validators:          []validator.Int64{int64validator.Between(30, 1440)},
				MarkdownDescription: "How long the window stays open, 30-1440 minutes. A restart that started inside it finishes after it closes.",
			},
		},
	}
}

func maintenanceWindowDataSourceAttribute() datasourceschema.SingleNestedAttribute {
	return datasourceschema.SingleNestedAttribute{
		Computed:            true,
		MarkdownDescription: "Weekly slot, in UTC, for restarts; null when the cluster has none.",
		Attributes: map[string]datasourceschema.Attribute{
			"day_of_week":      datasourceschema.StringAttribute{Computed: true},
			"start_hour":       datasourceschema.Int64Attribute{Computed: true},
			"start_minute":     datasourceschema.Int64Attribute{Computed: true},
			"duration_minutes": datasourceschema.Int64Attribute{Computed: true},
		},
	}
}

func maintenanceWindowToProto(o types.Object) *serverv1.MaintenanceWindow {
	if o.IsNull() || o.IsUnknown() {
		return nil
	}
	attrs := o.Attributes()
	return &serverv1.MaintenanceWindow{
		DayOfWeek:       int32(slices.Index(weekdays, attrs["day_of_week"].(types.String).ValueString())),
		StartHour:       int32(attrs["start_hour"].(types.Int64).ValueInt64()),
		StartMinute:     int32(attrs["start_minute"].(types.Int64).ValueInt64()),
		DurationMinutes: int32(attrs["duration_minutes"].(types.Int64).ValueInt64()),
	}
}

func maintenanceWindowFromProto(w *serverv1.MaintenanceWindow) types.Object {
	if w == nil {
		return types.ObjectNull(maintenanceWindowAttrTypes)
	}
	return types.ObjectValueMust(maintenanceWindowAttrTypes, map[string]attr.Value{
		"day_of_week":      types.StringValue(weekdays[w.GetDayOfWeek()]),
		"start_hour":       types.Int64Value(int64(w.GetStartHour())),
		"start_minute":     types.Int64Value(int64(w.GetStartMinute())),
		"duration_minutes": types.Int64Value(int64(w.GetDurationMinutes())),
	})
}

func keepsEndpoints(paths []string) bool {
	return !slices.ContainsFunc(paths, func(p string) bool { return p != maintenanceWindowRoot })
}
