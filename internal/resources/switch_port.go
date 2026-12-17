package resources

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/Daily-Nerd/terraform-provider-omada/internal/client"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var _ resource.Resource = &SwitchPortResource{}
var _ resource.ResourceWithImportState = &SwitchPortResource{}
var _ resource.ResourceWithValidateConfig = &SwitchPortResource{}

// SwitchPortResource manages a single switch port via PATCH
// /switches/{mac}/ports/{port}. Compared to omada_device_switch (which
// manages the entire switch + ports[] in one resource), this resource
// gives per-port granularity for cleaner for_each iteration, single-port
// plans, and per-port import.
type SwitchPortResource struct {
	client *client.Client
}

// SwitchPortResourceModel maps the resource schema to Go types.
type SwitchPortResourceModel struct {
	ID        types.String `tfsdk:"id"`
	SiteID    types.String `tfsdk:"site_id"`
	DeviceMAC types.String `tfsdk:"device_mac"`
	Port      types.Int64  `tfsdk:"port"`

	Name                      types.String `tfsdk:"name"`
	Disable                   types.Bool   `tfsdk:"disable"`
	ProfileID                 types.String `tfsdk:"profile_id"`
	ProfileOverrideEnable     types.Bool   `tfsdk:"profile_override_enable"`
	ProfileVlanOverrideEnable types.Bool   `tfsdk:"profile_vlan_override_enable"`
	NativeNetworkID           types.String `tfsdk:"native_network_id"`
	NetworkTagsSetting        types.Int64  `tfsdk:"network_tags_setting"`
	TagNetworkIDs             types.List   `tfsdk:"tag_network_ids"`
	UntagNetworkIDs           types.List   `tfsdk:"untag_network_ids"`
	VoiceNetworkEnable        types.Bool   `tfsdk:"voice_network_enable"`
	VoiceDscpEnable           types.Bool   `tfsdk:"voice_dscp_enable"`
	Speed                     types.Int64  `tfsdk:"speed"`
	Operation                 types.String `tfsdk:"operation"`
	MirroredPorts             types.Set    `tfsdk:"mirrored_ports"`
}

func NewSwitchPortResource() resource.Resource {
	return &SwitchPortResource{}
}

func (r *SwitchPortResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_switch_port"
}

func (r *SwitchPortResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manages a single port on an Omada-managed switch via PATCH /switches/{mac}/ports/{port}. " +
			"Use this when you want per-port granularity (one resource per port) — the alternative " +
			"`omada_device_switch.ports[]` nested attribute manages the whole switch in one resource.\n\n" +
			"Switch ports are not creatable or destroyable — they always exist on adopted hardware. " +
			"Resource semantics:\n" +
			"  - Create = upsert: PATCH the port with the declared settings.\n" +
			"  - Update = PATCH the port with the new settings.\n" +
			"  - Delete = remove from Terraform state. The port keeps its current settings on the " +
			"switch (no API call). To revert a port to defaults, set `profile_override_enable=false` " +
			"and clear the override fields, then `terraform apply`, then `terraform state rm`.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description: "Synthetic resource ID — '{device_mac}:{port}'.",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"site_id": siteIDResourceSchema(),
			"device_mac": schema.StringAttribute{
				Description: "MAC address of the switch device. Forces replacement when changed.",
				Required:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"port": schema.Int64Attribute{
				Description: "1-based port number on the switch. Forces replacement when changed.",
				Required:    true,
				PlanModifiers: []planmodifier.Int64{
					int64RequiresReplace{},
				},
			},
			"name": schema.StringAttribute{
				Description: "Friendly port name shown in the Omada UI.",
				Optional:    true,
				Computed:    true,
			},
			"disable": schema.BoolAttribute{
				Description: "Administratively shut down the port.",
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(false),
			},
			"profile_id": schema.StringAttribute{
				Description: "ID of the omada_port_profile to apply to this port. " +
					"Mutually exclusive with `profile_override_enable=true` + per-port VLAN fields.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"profile_override_enable": schema.BoolAttribute{
				Description: "When true, this port uses the per-port `native_network_id` / " +
					"`tag_network_ids` / `untag_network_ids` settings instead of the assigned profile.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
			"profile_vlan_override_enable": schema.BoolAttribute{
				Description: "Per-port VLAN override enable. Automatically forced to true when " +
					"`profile_override_enable=true` and `native_network_id` is set (required by " +
					"access_* profiles; omitting it returns controller error -39840). " +
					"Computed from the controller on Read; set explicitly only when needed.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.Bool{
					boolplanmodifier.UseStateForUnknown(),
				},
			},
			"native_network_id": schema.StringAttribute{
				Description: "Native (untagged / PVID) network ID for this port. Only honored when " +
					"`profile_override_enable=true`.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"network_tags_setting": schema.Int64Attribute{
				Description: "VLAN tagging mode: 0=general (controller default), 1=trunk, 2=access. " +
					"Only honored when `profile_override_enable=true`. When override is off, " +
					"the controller derives this value from the port profile and a user-supplied " +
					"value is ignored — leave unset to track the controller's value cleanly.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.UseStateForUnknown(),
				},
			},
			"tag_network_ids": schema.ListAttribute{
				Description: "List of tagged VLAN network IDs. Only honored when " +
					"`profile_override_enable=true`.",
				Optional:    true,
				Computed:    true,
				ElementType: types.StringType,
				PlanModifiers: []planmodifier.List{
					listplanmodifier.UseStateForUnknown(),
				},
			},
			"untag_network_ids": schema.ListAttribute{
				Description: "Read-only list of untagged VLAN network IDs. The openapi/v1 write " +
					"path does not accept this field — the controller derives untag=[native] " +
					"automatically. BREAKING CHANGE: remove `untag_network_ids` from your HCL " +
					"when upgrading from a prior version. This attribute is now Computed-only.",
				Computed:    true,
				ElementType: types.StringType,
				PlanModifiers: []planmodifier.List{
					listplanmodifier.UseStateForUnknown(),
				},
			},
			"voice_network_enable": schema.BoolAttribute{
				Description: "Enable voice VLAN on this port. Requires controller voice VLAN configuration.",
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(false),
			},
			"voice_dscp_enable": schema.BoolAttribute{
				Description: "Enable DSCP marking for voice traffic on this port.",
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(false),
			},
			"speed": schema.Int64Attribute{
				Description: "Configured port speed code (" + client.SpeedCodeDescription() + "). " +
					"Specific code support depends on the switch model. This is the configured " +
					"value, not the negotiated link speed; the controller's api/v2 `speed` field " +
					"reports the live link and is not used here. When profile_override_enable is " +
					"false the port follows its profile and the configured value reads as 0.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.UseStateForUnknown(),
				},
			},
			"operation": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString("switching"),
				Description: "Port role: \"switching\" (normal, default) or \"mirroring\" (this port is a SPAN destination).",
			},
			"mirrored_ports": schema.SetAttribute{
				Optional:    true,
				ElementType: types.Int64Type,
				Description: "Source port numbers mirrored to this destination port. Only valid when operation = \"mirroring\". Order-independent.",
			},
		},
	}
}

func (r *SwitchPortResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *client.Client, got: %T", req.ProviderData),
		)
		return
	}
	r.client = c
}

// buildSwitchPortPatchPayload is retained SOLELY for rollback safety.
// New callers MUST NOT use this function. Use buildSwitchPortV2Body instead,
// which produces the openapi/v1 dialect required by UpdateSwitchPortV2.
// This builder targets the legacy api/v2 /switches/{mac}/ports/{port} endpoint,
// which the Create/Update handlers no longer call.
func buildSwitchPortPatchPayload(ctx context.Context, m *SwitchPortResourceModel, diags *[]error) map[string]interface{} {
	payload := map[string]interface{}{
		"port":                  m.Port.ValueInt64(),
		"disable":               m.Disable.ValueBool(),
		"profileOverrideEnable": m.ProfileOverrideEnable.ValueBool(),
		"voiceNetworkEnable":    m.VoiceNetworkEnable.ValueBool(),
		"voiceDscpEnable":       m.VoiceDscpEnable.ValueBool(),
		"networkTagsSetting":    m.NetworkTagsSetting.ValueInt64(),
		"speed":                 m.Speed.ValueInt64(),
	}

	if !m.Name.IsNull() && !m.Name.IsUnknown() {
		payload["name"] = m.Name.ValueString()
	}
	if !m.ProfileID.IsNull() && !m.ProfileID.IsUnknown() && m.ProfileID.ValueString() != "" {
		payload["profileId"] = m.ProfileID.ValueString()
	}
	if !m.NativeNetworkID.IsNull() && !m.NativeNetworkID.IsUnknown() && m.NativeNetworkID.ValueString() != "" {
		payload["nativeNetworkId"] = m.NativeNetworkID.ValueString()
	}
	if !m.TagNetworkIDs.IsNull() && !m.TagNetworkIDs.IsUnknown() {
		var ids []string
		d := m.TagNetworkIDs.ElementsAs(ctx, &ids, false)
		if d.HasError() {
			for _, e := range d.Errors() {
				*diags = append(*diags, fmt.Errorf("%s: %s", e.Summary(), e.Detail()))
			}
			return nil
		}
		payload["tagNetworkIds"] = ids
	}
	if !m.UntagNetworkIDs.IsNull() && !m.UntagNetworkIDs.IsUnknown() {
		var ids []string
		d := m.UntagNetworkIDs.ElementsAs(ctx, &ids, false)
		if d.HasError() {
			for _, e := range d.Errors() {
				*diags = append(*diags, fmt.Errorf("%s: %s", e.Summary(), e.Detail()))
			}
			return nil
		}
		payload["untagNetworkIds"] = ids
	}
	return payload
}

// buildSwitchPortV2Body converts the Terraform model to the openapi/v1 PATCH
// body (client.SwitchPortV2).
//
// Three-state rule for Optional+Computed attributes:
//   - Unknown (Computed, user did not configure) → nil pointer / empty string
//     with omitempty → field omitted from JSON → controller preserves current.
//   - Null (user explicitly cleared) → pointer to zero/empty → field sent as
//     zero/[] → controller applies the cleared value.
//   - Known → pointer to value → field sent as configured.
//
// NOTE: profileVlanOverrideEnable is passed through from the model as-is.
// The force logic (when profileOverrideEnable=true + nativeNetworkId set →
// force profileVlanOverrideEnable=true) lives in UpdateSwitchPortV2, not here.
// Override coupling for mirroring IS applied here so the body is self-consistent.
func buildSwitchPortV2Body(ctx context.Context, m *SwitchPortResourceModel, diags *[]error) *client.SwitchPortV2 {
	operation := m.Operation.ValueString()
	if operation == "" {
		operation = "switching"
	}
	// Effective override: mirroring requires Custom mode (the controller only
	// exposes the Operation selector under profileOverrideEnable=true), so a
	// mirror port is always overriding. Computed up front because the per-port
	// VLAN fields below are gated on it.
	effectiveOverride := m.ProfileOverrideEnable.ValueBool() || operation == "mirroring"

	body := &client.SwitchPortV2{
		Name:                      m.Name.ValueString(),
		ProfileOverrideEnable:     effectiveOverride,
		ProfileVlanOverrideEnable: m.ProfileVlanOverrideEnable.ValueBool(),
		VoiceNetworkEnable:        m.VoiceNetworkEnable.ValueBool(),
		Operation:                 operation,
	}

	// ProfileID: known & non-empty → set; Unknown/Null/empty → omitempty drops it.
	if !m.ProfileID.IsUnknown() && m.ProfileID.ValueString() != "" {
		body.ProfileID = m.ProfileID.ValueString()
	}

	// Per-port VLAN fields (native / tagged / tag-mode) only matter when the port
	// overrides its profile. When override is OFF the profile governs VLAN config,
	// and sending per-port VLAN — especially tag IDs read back into state that may
	// be stale — makes the controller reject the write with -33837. So gate these
	// on the effective override; otherwise omit them and let the profile drive.
	if effectiveOverride {
		// NativeNetworkID: known & non-empty → set; omitempty handles the rest.
		if !m.NativeNetworkID.IsNull() && !m.NativeNetworkID.IsUnknown() && m.NativeNetworkID.ValueString() != "" {
			body.NativeNetworkID = m.NativeNetworkID.ValueString()
		}

		// NetworkTagsSetting: Unknown → nil (omit); Known/Null → &value (send).
		if !m.NetworkTagsSetting.IsUnknown() {
			v := int(m.NetworkTagsSetting.ValueInt64())
			body.NetworkTagsSetting = &v
		}

		// TagIDs (three-state):
		//   Unknown → nil (omit — controller preserves current tagged VLANs)
		//   Null    → &[]string{} (send [] — user explicitly cleared)
		//   Known   → &ids
		if m.TagNetworkIDs.IsUnknown() {
			// nil — omit from JSON
		} else if m.TagNetworkIDs.IsNull() {
			empty := []string{}
			body.TagIDs = &empty
		} else {
			var ids []string
			d := m.TagNetworkIDs.ElementsAs(ctx, &ids, false)
			if d.HasError() {
				for _, e := range d.Errors() {
					*diags = append(*diags, fmt.Errorf("%s: %s", e.Summary(), e.Detail()))
				}
				return nil
			}
			body.TagIDs = &ids
		}
	}

	// LinkSpeed/Duplex: derive ONLY when speed is Known; Unknown → both nil (omit).
	// Not gated on override — port speed is independent of the VLAN profile.
	if !m.Speed.IsUnknown() && !m.Speed.IsNull() {
		ls, dp := client.SpeedToLinkDuplex(int(m.Speed.ValueInt64()))
		body.LinkSpeed = &ls
		body.Duplex = &dp
	}

	if operation == "mirroring" && !m.MirroredPorts.IsNull() && !m.MirroredPorts.IsUnknown() {
		var ports []int64
		d := m.MirroredPorts.ElementsAs(ctx, &ports, false)
		if d.HasError() {
			for _, e := range d.Errors() {
				*diags = append(*diags, fmt.Errorf("%s: %s", e.Summary(), e.Detail()))
			}
			return nil
		}
		body.MirroredPorts = make([]int, 0, len(ports))
		for _, p := range ports {
			body.MirroredPorts = append(body.MirroredPorts, int(p))
		}
	}

	return body
}

// mirroredPortRefsToSet converts the per-switch GET mirroredPorts object array
// into a Terraform types.Set of int64 port numbers. Order-independent: the set
// type is inherently unordered, so terraform plan shows no drift regardless of
// the order the controller returns ports.
func mirroredPortRefsToSet(ctx context.Context, refs []client.MirroredPortRef) types.Set {
	vals := make([]int64, 0, len(refs))
	for _, r := range refs {
		vals = append(vals, int64(r.Port))
	}
	set, _ := types.SetValueFrom(ctx, types.Int64Type, vals)
	return set
}

// applySwitchPortToModel writes the API SwitchPort struct back into the
// Terraform model. Preserves null vs empty-list semantics for
// tag_network_ids and untag_network_ids.
func applySwitchPortToModel(ctx context.Context, m *SwitchPortResourceModel, p *client.SwitchPort) error {
	m.Port = types.Int64Value(int64(p.Port))
	m.Name = types.StringValue(p.Name)
	m.Disable = types.BoolValue(p.Disable)
	m.ProfileID = types.StringValue(p.ProfileID)
	m.ProfileOverrideEnable = types.BoolValue(p.ProfileOverrideEnable)
	m.ProfileVlanOverrideEnable = types.BoolValue(p.ProfileVlanOverrideEnable)
	m.NativeNetworkID = types.StringValue(p.NativeNetworkID)
	m.NetworkTagsSetting = types.Int64Value(int64(p.NetworkTagsSetting))
	m.VoiceNetworkEnable = types.BoolValue(p.VoiceNetworkEnable)
	m.VoiceDscpEnable = types.BoolValue(p.VoiceDscpEnable)
	// speed is the CONFIGURED code, derived from the configured linkSpeed/duplex.
	// api/v2 `speed` is the live negotiated link speed and must never be read
	// into a user-configurable attribute.
	if p.LinkSpeed != nil && p.Duplex != nil {
		if code, ok := client.LinkDuplexToSpeed(*p.LinkSpeed, *p.Duplex); ok {
			m.Speed = types.Int64Value(int64(code))
		}
	}
	if m.Speed.IsNull() || m.Speed.IsUnknown() {
		m.Speed = types.Int64Value(0)
	}

	operation := p.Operation
	if operation == "" {
		operation = "switching"
	}
	m.Operation = types.StringValue(operation)
	// mirrored_ports is Optional (not Computed): a non-mirror port has no mirror
	// sources, so the model must be Null — not an empty set — to match a null
	// config. Returning an empty set here triggers "inconsistent result after
	// apply" (planned null != applied empty-set).
	if len(p.MirroredPorts) == 0 {
		m.MirroredPorts = types.SetNull(types.Int64Type)
	} else {
		m.MirroredPorts = mirroredPortRefsToSet(ctx, p.MirroredPorts)
	}

	if len(p.TagNetworkIDs) == 0 && m.TagNetworkIDs.IsNull() {
		m.TagNetworkIDs = types.ListNull(types.StringType)
	} else {
		ids, diags := types.ListValueFrom(ctx, types.StringType, p.TagNetworkIDs)
		if diags.HasError() {
			return fmt.Errorf("decoding tag_network_ids: %v", diags)
		}
		m.TagNetworkIDs = ids
	}

	if len(p.UntagNetworkIDs) == 0 && m.UntagNetworkIDs.IsNull() {
		m.UntagNetworkIDs = types.ListNull(types.StringType)
	} else {
		ids, diags := types.ListValueFrom(ctx, types.StringType, p.UntagNetworkIDs)
		if diags.HasError() {
			return fmt.Errorf("decoding untag_network_ids: %v", diags)
		}
		m.UntagNetworkIDs = ids
	}
	return nil
}

func (r *SwitchPortResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan SwitchPortResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	siteID := plan.SiteID.ValueString()
	mac := plan.DeviceMAC.ValueString()
	port := int(plan.Port.ValueInt64())

	var buildErrs []error
	body := buildSwitchPortV2Body(ctx, &plan, &buildErrs)
	if len(buildErrs) > 0 {
		for _, e := range buildErrs {
			resp.Diagnostics.AddError("Building switch port payload", e.Error())
		}
		return
	}

	// UpdateSwitchPortV2 sends PATCH to openapi/v1 and re-reads via api/v2 GET.
	current, err := r.client.UpdateSwitchPortV2(ctx, siteID, mac, port, body)
	if err != nil {
		resp.Diagnostics.AddError("Error creating (PATCHing) switch port", err.Error())
		return
	}
	if err := applySwitchPortToModel(ctx, &plan, current); err != nil {
		resp.Diagnostics.AddError("Error decoding switch port", err.Error())
		return
	}
	plan.ID = types.StringValue(fmt.Sprintf("%s:%d", mac, port))

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *SwitchPortResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state SwitchPortResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	siteID := state.SiteID.ValueString()
	mac := state.DeviceMAC.ValueString()
	port := int(state.Port.ValueInt64())

	current, err := r.client.GetSwitchPort(ctx, siteID, mac, port)
	if err != nil {
		// Switch removed from controller (un-adopted), or port out of range.
		// Drop from state so terraform plan reports a recreate / remove.
		resp.State.RemoveResource(ctx)
		return
	}
	if err := applySwitchPortToModel(ctx, &state, current); err != nil {
		resp.Diagnostics.AddError("Error decoding switch port", err.Error())
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *SwitchPortResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan SwitchPortResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	var state SwitchPortResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	siteID := state.SiteID.ValueString()
	mac := state.DeviceMAC.ValueString()
	port := int(state.Port.ValueInt64())

	var buildErrs []error
	body := buildSwitchPortV2Body(ctx, &plan, &buildErrs)
	if len(buildErrs) > 0 {
		for _, e := range buildErrs {
			resp.Diagnostics.AddError("Building switch port payload", e.Error())
		}
		return
	}

	// UpdateSwitchPortV2 sends PATCH to openapi/v1 and re-reads via api/v2 GET.
	current, err := r.client.UpdateSwitchPortV2(ctx, siteID, mac, port, body)
	if err != nil {
		resp.Diagnostics.AddError("Error updating switch port", err.Error())
		return
	}
	plan.ID = state.ID
	plan.SiteID = state.SiteID
	plan.DeviceMAC = state.DeviceMAC
	if err := applySwitchPortToModel(ctx, &plan, current); err != nil {
		resp.Diagnostics.AddError("Error decoding switch port", err.Error())
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete is a no-op on the controller — switch ports always exist as long
// as the switch is adopted. We simply drop the resource from Terraform state
// without modifying the port. To revert a port to defaults, the user should
// declare those defaults in HCL, apply, and only then delete the resource.
func (r *SwitchPortResource) Delete(_ context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	resp.Diagnostics.AddWarning(
		"Switch port resource removed from state — port settings on the switch unchanged",
		"Switch ports cannot be physically deleted; they always exist as long as the switch is "+
			"adopted by the controller. The port keeps its current settings. To revert this port "+
			"to default values, declare the desired defaults in HCL and `terraform apply` BEFORE "+
			"removing the resource block.",
	)
}

func (r *SwitchPortResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	// Import ID format: '{site_id}/{device_mac}/{port}'
	parts := strings.Split(req.ID, "/")
	if len(parts) != 3 {
		resp.Diagnostics.AddError(
			"Invalid import ID",
			"Import ID must be in the format '{site_id}/{device_mac}/{port}', e.g. "+
				"'69fd06da.../AA-BB-CC-DD-EE-FF/5'.",
		)
		return
	}
	siteID, mac, portStr := parts[0], parts[1], parts[2]
	port, err := strconv.Atoi(portStr)
	if err != nil {
		resp.Diagnostics.AddError("Invalid port number in import ID", err.Error())
		return
	}

	current, err := r.client.GetSwitchPort(ctx, siteID, mac, port)
	if err != nil {
		resp.Diagnostics.AddError("Error reading switch port for import", err.Error())
		return
	}

	state := SwitchPortResourceModel{
		ID:              types.StringValue(fmt.Sprintf("%s:%d", mac, port)),
		SiteID:          types.StringValue(siteID),
		DeviceMAC:       types.StringValue(mac),
		Port:            types.Int64Value(int64(port)),
		TagNetworkIDs:   types.ListNull(types.StringType),
		UntagNetworkIDs: types.ListNull(types.StringType),
	}
	if err := applySwitchPortToModel(ctx, &state, current); err != nil {
		resp.Diagnostics.AddError("Error decoding imported switch port", err.Error())
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// validateMirrorConfig performs plan-time validation of the mirror-related
// fields. It is a pure function (no framework types) so it can be exercised
// directly by unit tests without standing up a full provider.
//
// Rules:
//  1. operation must be "" (not yet known), "switching", or "mirroring".
//  2. mirrored_ports may only be set when operation == "mirroring".
//  3. No source port may equal the destination port (destPort == model.Port).
//  4. Every source port must be >= 1.
//  5. operation == "mirroring" with profile_override_enable explicitly false
//     is rejected — mirroring requires override=true (forced by the builder
//     when unknown/unset, but explicit false is a user error).
//
// overrideEnable: the current value of profile_override_enable.
// overrideKnown:  true when the value is Known (not Null/Unknown).
func validateMirrorConfig(operation string, srcPorts []int64, destPort int64, overrideEnable bool, overrideKnown bool) error {
	if operation != "" && operation != "switching" && operation != "mirroring" {
		return fmt.Errorf("operation must be \"switching\" or \"mirroring\", got %q", operation)
	}
	if operation != "mirroring" {
		if len(srcPorts) > 0 {
			return fmt.Errorf("mirrored_ports may only be set when operation = \"mirroring\"")
		}
		return nil
	}
	// Reject explicitly false override with mirroring — the builder forces true
	// only when Unknown, so a Known false would survive to the API and break it.
	if overrideKnown && !overrideEnable {
		return fmt.Errorf("operation \"mirroring\" requires profile_override_enable = true (or unset — it will be forced true automatically)")
	}
	for _, p := range srcPorts {
		if p == destPort {
			return fmt.Errorf("mirrored_ports must not include the destination port %d", destPort)
		}
		if p < 1 {
			return fmt.Errorf("mirrored_ports values must be >= 1, got %d", p)
		}
	}
	return nil
}

// ValidateConfig implements resource.ResourceWithValidateConfig. It provides
// plan-time validation of the mirror configuration before any API call is made.
func (r *SwitchPortResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var model SwitchPortResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &model)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// If mirrored_ports is unknown (e.g. a reference not yet resolved), skip
	// validation — it will be re-run when the value is known.
	if model.MirroredPorts.IsUnknown() {
		return
	}

	var srcPorts []int64
	if !model.MirroredPorts.IsNull() {
		resp.Diagnostics.Append(model.MirroredPorts.ElementsAs(ctx, &srcPorts, false)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	// Determine if profile_override_enable is known (not Unknown/Null) and its value.
	overrideKnown := !model.ProfileOverrideEnable.IsUnknown() && !model.ProfileOverrideEnable.IsNull()
	overrideEnable := model.ProfileOverrideEnable.ValueBool()

	if err := validateMirrorConfig(model.Operation.ValueString(), srcPorts, model.Port.ValueInt64(), overrideEnable, overrideKnown); err != nil {
		resp.Diagnostics.AddError("Invalid port mirror configuration", err.Error())
	}
}

// int64RequiresReplace forces a resource recreation when the int64 attribute
// changes. Mirrors stringplanmodifier.RequiresReplace() but for Int64
// attributes. Used on the `port` attribute since the API key is the port
// number — changing it means a different port.
type int64RequiresReplace struct{}

func (m int64RequiresReplace) Description(_ context.Context) string {
	return "If the value of this attribute changes, Terraform will destroy and recreate the resource."
}
func (m int64RequiresReplace) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}
func (m int64RequiresReplace) PlanModifyInt64(_ context.Context, req planmodifier.Int64Request, resp *planmodifier.Int64Response) {
	if req.StateValue.IsNull() {
		return
	}
	if req.PlanValue.Equal(req.StateValue) {
		return
	}
	resp.RequiresReplace = true
}
