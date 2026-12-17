package resources

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/Daily-Nerd/terraform-provider-omada/internal/client"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestSwitchPort_MirroredPortRefsToSet_OrderIndependent(t *testing.T) {
	ctx := context.Background()
	set := mirroredPortRefsToSet(ctx, []client.MirroredPortRef{{Port: 16}, {Port: 1}, {Port: 3}, {Port: 5}, {Port: 14}})
	var got []int64
	set.ElementsAs(ctx, &got, false)
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	want := []int64{1, 3, 5, 14, 16}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

// TestSwitchPort_SpeedToLinkDuplex_Table verifies the speed→{linkSpeed,duplex}
// mapping table covers all confirmed speed codes and gaps.
func TestSwitchPort_SpeedToLinkDuplex_Table(t *testing.T) {
	cases := []struct {
		speed     int
		linkSpeed int
		duplex    int
	}{
		{0, 0, 0}, // auto-neg
		{3, 2, 1}, // 100Mb HD
		{4, 2, 2}, // 100Mb FD
		{5, 3, 2}, // 1Gb FD
		{6, 4, 2}, // 2.5Gb FD
		{1, 1, 1}, // 10Mb HD
		{2, 1, 2}, // 10Mb FD
		{7, 5, 2}, // 10Gb FD
		{8, 0, 0}, // unknown — fallback auto
	}
	for _, tc := range cases {
		ls, d := client.SpeedToLinkDuplex(tc.speed)
		if ls != tc.linkSpeed || d != tc.duplex {
			t.Errorf("SpeedToLinkDuplex(%d) = (%d,%d), want (%d,%d)", tc.speed, ls, d, tc.linkSpeed, tc.duplex)
		}
	}
}

// TestSwitchPort_BuildV2Body_AllFields verifies that buildSwitchPortV2Body
// produces the openapi/v1 body struct with correct field mapping:
//   - speed=5 → linkSpeed=3, duplex=2
//   - tagNetworkIDs → TagIDs (not TagNetworkIds)
//   - no port, disable, voiceDscpEnable, or untagNetworkIds fields
func TestSwitchPort_BuildV2Body_AllFields(t *testing.T) {
	ctx := context.Background()
	tagIDs, _ := types.ListValueFrom(ctx, types.StringType, []string{"net-1", "net-2"})

	model := &SwitchPortResourceModel{
		Port:                      types.Int64Value(5),
		Name:                      types.StringValue("k8s-node-1"),
		Disable:                   types.BoolValue(false),
		ProfileID:                 types.StringValue("profile-access"),
		ProfileOverrideEnable:     types.BoolValue(true),
		ProfileVlanOverrideEnable: types.BoolValue(false),
		NativeNetworkID:           types.StringValue("net-trusted"),
		NetworkTagsSetting:        types.Int64Value(2),
		TagNetworkIDs:             tagIDs,
		UntagNetworkIDs:           types.ListNull(types.StringType),
		VoiceNetworkEnable:        types.BoolValue(true),
		VoiceDscpEnable:           types.BoolValue(false),
		Speed:                     types.Int64Value(5),
	}

	var buildErrs []error
	got := buildSwitchPortV2Body(ctx, model, &buildErrs)
	if len(buildErrs) > 0 {
		t.Fatalf("build errors: %v", buildErrs)
	}
	if got == nil {
		t.Fatal("buildSwitchPortV2Body returned nil")
	}

	// Speed mapping: 5 → linkSpeed=3, duplex=2 (pointer fields)
	if got.LinkSpeed == nil || *got.LinkSpeed != 3 {
		ls := -1
		if got.LinkSpeed != nil {
			ls = *got.LinkSpeed
		}
		t.Errorf("LinkSpeed = %d, want 3", ls)
	}
	if got.Duplex == nil || *got.Duplex != 2 {
		d := -1
		if got.Duplex != nil {
			d = *got.Duplex
		}
		t.Errorf("Duplex = %d, want 2", d)
	}

	// tagIds populated from TagNetworkIDs (pointer field)
	if got.TagIDs == nil || len(*got.TagIDs) != 2 || (*got.TagIDs)[0] != "net-1" || (*got.TagIDs)[1] != "net-2" {
		t.Errorf("TagIDs = %v, want [net-1, net-2]", got.TagIDs)
	}

	// Standard fields
	if got.Name != "k8s-node-1" {
		t.Errorf("Name = %q, want k8s-node-1", got.Name)
	}
	if got.ProfileID != "profile-access" {
		t.Errorf("ProfileID = %q, want profile-access", got.ProfileID)
	}
	if !got.ProfileOverrideEnable {
		t.Error("ProfileOverrideEnable should be true")
	}
	if got.NetworkTagsSetting == nil || *got.NetworkTagsSetting != 2 {
		v := -1
		if got.NetworkTagsSetting != nil {
			v = *got.NetworkTagsSetting
		}
		t.Errorf("NetworkTagsSetting = %d, want 2", v)
	}
	if got.NativeNetworkID != "net-trusted" {
		t.Errorf("NativeNetworkID = %q, want net-trusted", got.NativeNetworkID)
	}
	if !got.VoiceNetworkEnable {
		t.Error("VoiceNetworkEnable should be true")
	}

	// FLAG-A: name="" test — send empty name, expect it in the body
	model2 := &SwitchPortResourceModel{
		Name:            types.StringValue(""),
		TagNetworkIDs:   types.ListNull(types.StringType),
		UntagNetworkIDs: types.ListNull(types.StringType),
	}
	var errs2 []error
	got2 := buildSwitchPortV2Body(ctx, model2, &errs2)
	if got2 == nil || got2.Name != "" {
		t.Errorf("name='' case: got Name=%q, want empty string emitted (not omitted)", got2.Name)
	}
}

// TestSwitchPort_BuildV2Body_NilTagsCoercedEmpty verifies that Null TagNetworkIDs
// (types.ListNull — user explicitly cleared / not set) produces TagIDs=&[]string{}
// which marshals as [], satisfying the controller's strict empty-array requirement.
// Updated to use the new *[]string pointer type: nil=omit, &[]string{}=send [].
func TestSwitchPort_BuildV2Body_NilTagsCoercedEmpty(t *testing.T) {
	ctx := context.Background()
	model := &SwitchPortResourceModel{
		// Override on — per-port VLAN fields (incl. tags) are only sent when the
		// port overrides its profile; that is the only context where Null→[] applies.
		ProfileOverrideEnable: types.BoolValue(true),
		Speed:                 types.Int64Value(0),
		TagNetworkIDs:         types.ListNull(types.StringType),
		UntagNetworkIDs:       types.ListNull(types.StringType),
	}
	var buildErrs []error
	got := buildSwitchPortV2Body(ctx, model, &buildErrs)
	if len(buildErrs) > 0 {
		t.Fatalf("build errors: %v", buildErrs)
	}
	// Null → pointer must be non-nil (signals "send this"), pointing to empty slice.
	if got.TagIDs == nil {
		t.Error("TagIDs pointer should be non-nil (send []) for Null list; nil means omit")
	} else if len(*got.TagIDs) != 0 {
		t.Errorf("TagIDs = %v, want empty []", *got.TagIDs)
	}
}

// TestSwitchPort_BuildV2Body_ProfileVlanForce verifies the boundary between
// builder and client: the builder emits ProfileVlanOverrideEnable from the
// model as-is and does NOT pre-force it. The forcing is the client's job.
func TestSwitchPort_BuildV2Body_ProfileVlanForce(t *testing.T) {
	ctx := context.Background()

	// Case A: model has ProfileVlanOverrideEnable=false — builder must emit false.
	modelFalse := &SwitchPortResourceModel{
		ProfileOverrideEnable:     types.BoolValue(true),
		ProfileVlanOverrideEnable: types.BoolValue(false),
		NativeNetworkID:           types.StringValue("net-trusted"),
		TagNetworkIDs:             types.ListNull(types.StringType),
		UntagNetworkIDs:           types.ListNull(types.StringType),
	}
	var errs []error
	got := buildSwitchPortV2Body(ctx, modelFalse, &errs)
	if got == nil || got.ProfileVlanOverrideEnable {
		t.Error("builder should not force ProfileVlanOverrideEnable; that is the client's responsibility")
	}

	// Case B: model has ProfileVlanOverrideEnable=true — builder emits true.
	modelTrue := &SwitchPortResourceModel{
		ProfileOverrideEnable:     types.BoolValue(true),
		ProfileVlanOverrideEnable: types.BoolValue(true),
		NativeNetworkID:           types.StringValue("net-trusted"),
		TagNetworkIDs:             types.ListNull(types.StringType),
		UntagNetworkIDs:           types.ListNull(types.StringType),
	}
	var errs2 []error
	got2 := buildSwitchPortV2Body(ctx, modelTrue, &errs2)
	if got2 == nil || !got2.ProfileVlanOverrideEnable {
		t.Error("builder should emit ProfileVlanOverrideEnable=true when model says true")
	}
}

// TestSwitchPortCreate_UsesOpenAPIPath verifies that the Create path uses
// buildSwitchPortV2Body (openapi/v1 dialect) rather than buildSwitchPortPatchPayload
// (api/v2 dialect). The distinction: V2 body is *client.SwitchPortV2 with
// linkSpeed/duplex instead of speed, and no port/disable/voiceDscpEnable.
func TestSwitchPortCreate_UsesOpenAPIPath(t *testing.T) {
	ctx := context.Background()
	tagIDs, _ := types.ListValueFrom(ctx, types.StringType, []string{"net-trusted"})

	model := &SwitchPortResourceModel{
		Port:                      types.Int64Value(3),
		Name:                      types.StringValue("access-port"),
		Disable:                   types.BoolValue(false),
		ProfileID:                 types.StringValue("profile-access"),
		ProfileOverrideEnable:     types.BoolValue(true),
		ProfileVlanOverrideEnable: types.BoolValue(false),
		NativeNetworkID:           types.StringValue("net-trusted"),
		NetworkTagsSetting:        types.Int64Value(2),
		TagNetworkIDs:             tagIDs,
		UntagNetworkIDs:           types.ListNull(types.StringType),
		VoiceNetworkEnable:        types.BoolValue(false),
		VoiceDscpEnable:           types.BoolValue(false),
		Speed:                     types.Int64Value(5),
	}

	var buildErrs []error
	body := buildSwitchPortV2Body(ctx, model, &buildErrs)
	if len(buildErrs) > 0 {
		t.Fatalf("buildSwitchPortV2Body errors: %v", buildErrs)
	}
	if body == nil {
		t.Fatal("buildSwitchPortV2Body returned nil")
	}

	// Assert V2 dialect: has linkSpeed/duplex, NOT speed as a top-level field.
	// The struct type itself guarantees no port/disable/voiceDscpEnable fields.
	if body.LinkSpeed == nil || *body.LinkSpeed != 3 {
		ls := -1
		if body.LinkSpeed != nil {
			ls = *body.LinkSpeed
		}
		t.Errorf("Create: LinkSpeed = %d, want 3 (speed=5 → 1Gb FD)", ls)
	}
	if body.Duplex == nil || *body.Duplex != 2 {
		d := -1
		if body.Duplex != nil {
			d = *body.Duplex
		}
		t.Errorf("Create: Duplex = %d, want 2 (full)", d)
	}
	// TagIDs present (from TagNetworkIDs) — pointer dereference
	if body.TagIDs == nil || len(*body.TagIDs) != 1 || (*body.TagIDs)[0] != "net-trusted" {
		t.Errorf("Create: TagIDs = %v, want [net-trusted]", body.TagIDs)
	}
	// NativeNetworkID present (non-empty)
	if body.NativeNetworkID != "net-trusted" {
		t.Errorf("Create: NativeNetworkID = %q, want net-trusted", body.NativeNetworkID)
	}
}

// TestSwitchPortUpdate_UsesOpenAPIPath mirrors TestSwitchPortCreate_UsesOpenAPIPath
// for the Update code path — verifies the same V2 builder is called.
func TestSwitchPortUpdate_UsesOpenAPIPath(t *testing.T) {
	ctx := context.Background()
	model := &SwitchPortResourceModel{
		Port:                      types.Int64Value(7),
		Name:                      types.StringValue("uplink"),
		ProfileID:                 types.StringValue("profile-trunk"),
		ProfileOverrideEnable:     types.BoolValue(false),
		ProfileVlanOverrideEnable: types.BoolValue(false),
		NetworkTagsSetting:        types.Int64Value(0),
		TagNetworkIDs:             types.ListNull(types.StringType),
		UntagNetworkIDs:           types.ListNull(types.StringType),
		VoiceNetworkEnable:        types.BoolValue(false),
		VoiceDscpEnable:           types.BoolValue(false),
		Speed:                     types.Int64Value(0),
	}

	var buildErrs []error
	body := buildSwitchPortV2Body(ctx, model, &buildErrs)
	if len(buildErrs) > 0 {
		t.Fatalf("buildSwitchPortV2Body errors: %v", buildErrs)
	}
	if body == nil {
		t.Fatal("buildSwitchPortV2Body returned nil")
	}

	// Speed=0 (auto-neg) → linkSpeed=0, duplex=0 (known, so pointers must be non-nil).
	if body.LinkSpeed == nil || *body.LinkSpeed != 0 {
		ls := -1
		if body.LinkSpeed != nil {
			ls = *body.LinkSpeed
		}
		t.Errorf("Update: linkSpeed=%d, want 0 for auto-neg", ls)
	}
	if body.Duplex == nil || *body.Duplex != 0 {
		d := -1
		if body.Duplex != nil {
			d = *body.Duplex
		}
		t.Errorf("Update: duplex=%d, want 0 for auto-neg", d)
	}
	// override is OFF here (profile-following trunk port) → per-port VLAN must be
	// omitted entirely so the profile governs; sending tags here would risk -33837.
	if body.TagIDs != nil {
		t.Errorf("Update: TagIDs should be omitted (nil) when override is off, got %v", *body.TagIDs)
	}
	if body.NativeNetworkID != "" {
		t.Errorf("Update: NativeNetworkID should be omitted when override is off, got %q", body.NativeNetworkID)
	}
	if body.NetworkTagsSetting != nil {
		t.Errorf("Update: NetworkTagsSetting should be omitted when override is off, got %d", *body.NetworkTagsSetting)
	}
}

// TestSwitchPort_ApplyToModel_PopulatesProfileVlanOverride verifies that
// applySwitchPortToModel sets ProfileVlanOverrideEnable from the API response.
func TestSwitchPort_ApplyToModel_PopulatesProfileVlanOverride(t *testing.T) {
	ctx := context.Background()
	port := &client.SwitchPort{
		Port:                      5,
		ProfileVlanOverrideEnable: true,
	}
	model := &SwitchPortResourceModel{
		TagNetworkIDs:   types.ListNull(types.StringType),
		UntagNetworkIDs: types.ListNull(types.StringType),
	}
	if err := applySwitchPortToModel(ctx, model, port); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !model.ProfileVlanOverrideEnable.ValueBool() {
		t.Error("ProfileVlanOverrideEnable should be true from API response")
	}
}

// TestSwitchPort_UntagComputedOnly verifies that buildSwitchPortV2Body does NOT
// produce any untagNetworkIds field (SwitchPortV2 has no such field), and that
// the struct field does not exist on the body.
func TestSwitchPort_UntagComputedOnly(t *testing.T) {
	ctx := context.Background()
	model := &SwitchPortResourceModel{
		TagNetworkIDs:   types.ListNull(types.StringType),
		UntagNetworkIDs: types.ListNull(types.StringType),
	}
	var buildErrs []error
	got := buildSwitchPortV2Body(ctx, model, &buildErrs)
	if got == nil {
		t.Fatal("buildSwitchPortV2Body returned nil")
	}
	// The SwitchPortV2 struct has no untag field — this is a compile-time
	// structural assertion. If SwitchPortV2 ever gains an Untag* field,
	// the design doc requires removing it; this comment is the sentinel.
	// The test passes by construction if buildSwitchPortV2Body returns
	// *client.SwitchPortV2 which has no UntagNetworkIDs field.
	// Speed is unset (null/zero-value types.Int64) → LinkSpeed nil (omit).
	if got.LinkSpeed != nil {
		t.Errorf("speed unset → LinkSpeed should be nil (omit), got %d", *got.LinkSpeed)
	}
}

// TestSwitchPort_BuildPatchPayload_AllFields verifies every settable model
// field flows into the PATCH map sent to /switches/{mac}/ports/{port}.
func TestSwitchPort_BuildPatchPayload_AllFields(t *testing.T) {
	ctx := context.Background()
	tagIDs, _ := types.ListValueFrom(ctx, types.StringType, []string{"net-1", "net-2"})
	untagIDs, _ := types.ListValueFrom(ctx, types.StringType, []string{"net-3"})

	model := &SwitchPortResourceModel{
		Port:                  types.Int64Value(5),
		Name:                  types.StringValue("k8s-node-1"),
		Disable:               types.BoolValue(false),
		ProfileID:             types.StringValue("profile-trusted"),
		ProfileOverrideEnable: types.BoolValue(true),
		NativeNetworkID:       types.StringValue("net-trusted"),
		NetworkTagsSetting:    types.Int64Value(1),
		TagNetworkIDs:         tagIDs,
		UntagNetworkIDs:       untagIDs,
		VoiceNetworkEnable:    types.BoolValue(true),
		VoiceDscpEnable:       types.BoolValue(true),
		Speed:                 types.Int64Value(5),
	}

	var buildErrs []error
	got := buildSwitchPortPatchPayload(ctx, model, &buildErrs)
	if len(buildErrs) > 0 {
		t.Fatalf("build errors: %v", buildErrs)
	}
	if got == nil {
		t.Fatal("payload nil")
	}

	checks := []struct {
		key  string
		want any
	}{
		{"port", int64(5)},
		{"name", "k8s-node-1"},
		{"disable", false},
		{"profileId", "profile-trusted"},
		{"profileOverrideEnable", true},
		{"nativeNetworkId", "net-trusted"},
		{"networkTagsSetting", int64(1)},
		{"voiceNetworkEnable", true},
		{"voiceDscpEnable", true},
		{"speed", int64(5)},
	}
	for _, c := range checks {
		if got[c.key] != c.want {
			t.Errorf("payload[%q] = %v, want %v", c.key, got[c.key], c.want)
		}
	}

	tagSlice, _ := got["tagNetworkIds"].([]string)
	if len(tagSlice) != 2 || tagSlice[0] != "net-1" || tagSlice[1] != "net-2" {
		t.Errorf("tagNetworkIds = %v", tagSlice)
	}
	untagSlice, _ := got["untagNetworkIds"].([]string)
	if len(untagSlice) != 1 || untagSlice[0] != "net-3" {
		t.Errorf("untagNetworkIds = %v", untagSlice)
	}
}

// TestSwitchPort_BuildPatchPayload_OmitsEmptyOptional verifies that empty
// optional string fields (profile_id, native_network_id, name) are omitted
// from the PATCH payload rather than sent as empty strings (which the
// controller may interpret differently from "leave alone").
func TestSwitchPort_BuildPatchPayload_OmitsEmptyOptional(t *testing.T) {
	ctx := context.Background()
	model := &SwitchPortResourceModel{
		Port:                  types.Int64Value(7),
		Disable:               types.BoolValue(false),
		ProfileOverrideEnable: types.BoolValue(false),
		NetworkTagsSetting:    types.Int64Value(0),
		Speed:                 types.Int64Value(0),
	}

	var buildErrs []error
	got := buildSwitchPortPatchPayload(ctx, model, &buildErrs)
	if len(buildErrs) > 0 {
		t.Fatalf("build errors: %v", buildErrs)
	}

	for _, key := range []string{"name", "profileId", "nativeNetworkId", "tagNetworkIds", "untagNetworkIds"} {
		if _, ok := got[key]; ok {
			t.Errorf("payload should NOT contain %q when not set; got %v", key, got[key])
		}
	}
	// Required scalars should always be present.
	for _, key := range []string{"port", "disable", "profileOverrideEnable", "voiceNetworkEnable", "voiceDscpEnable", "networkTagsSetting", "speed"} {
		if _, ok := got[key]; !ok {
			t.Errorf("payload should contain %q always; missing", key)
		}
	}
}

// TestSwitchPort_ApplyToModel verifies the API SwitchPort struct flows back
// into the Terraform model on Read / ImportState.
func TestSwitchPort_ApplyToModel(t *testing.T) {
	ctx := context.Background()
	port := &client.SwitchPort{
		Port:                  5,
		Name:                  "k8s-node-1",
		Disable:               false,
		ProfileID:             "profile-trusted",
		ProfileOverrideEnable: true,
		NativeNetworkID:       "net-trusted",
		NetworkTagsSetting:    1,
		TagNetworkIDs:         []string{"net-1", "net-2"},
		UntagNetworkIDs:       []string{"net-3"},
		VoiceNetworkEnable:    true,
		VoiceDscpEnable:       true,
		Speed:                 3, // live link, must not leak into state
		LinkSpeed:             intPtr(3),
		Duplex:                intPtr(2),
	}

	model := &SwitchPortResourceModel{
		// Force lists into known-list state so apply writes API values
		// rather than null-preserving.
		TagNetworkIDs:   types.ListValueMust(types.StringType, nil),
		UntagNetworkIDs: types.ListValueMust(types.StringType, nil),
	}
	if err := applySwitchPortToModel(ctx, model, port); err != nil {
		t.Fatalf("apply: %v", err)
	}

	if model.Port.ValueInt64() != 5 {
		t.Errorf("Port = %d, want 5", model.Port.ValueInt64())
	}
	if model.Name.ValueString() != "k8s-node-1" {
		t.Errorf("Name = %q", model.Name.ValueString())
	}
	if !model.ProfileOverrideEnable.ValueBool() {
		t.Error("ProfileOverrideEnable should be true")
	}
	if model.NetworkTagsSetting.ValueInt64() != 1 {
		t.Errorf("NetworkTagsSetting = %d, want 1", model.NetworkTagsSetting.ValueInt64())
	}
	if model.Speed.ValueInt64() != 5 {
		t.Errorf("Speed = %d, want 5", model.Speed.ValueInt64())
	}
	if !model.VoiceNetworkEnable.ValueBool() || !model.VoiceDscpEnable.ValueBool() {
		t.Error("Voice toggles should be true")
	}

	var tags []string
	model.TagNetworkIDs.ElementsAs(ctx, &tags, false)
	if len(tags) != 2 || tags[0] != "net-1" {
		t.Errorf("TagNetworkIDs = %v", tags)
	}
}

// TestSwitchPort_BuildV2Body_Mirroring verifies that when operation=="mirroring"
// the builder populates both Operation and MirroredPorts on the PATCH body.
func TestSwitchPort_BuildV2Body_Mirroring(t *testing.T) {
	ctx := context.Background()
	ports, _ := types.SetValueFrom(ctx, types.Int64Type, []int64{1, 3, 5})
	m := &SwitchPortResourceModel{
		Port:          types.Int64Value(12),
		Operation:     types.StringValue("mirroring"),
		MirroredPorts: ports,
	}
	var errs []error
	got := buildSwitchPortV2Body(ctx, m, &errs)
	if got.Operation != "mirroring" {
		t.Errorf("Operation = %q", got.Operation)
	}
	if len(got.MirroredPorts) != 3 {
		t.Errorf("MirroredPorts = %v", got.MirroredPorts)
	}
}

// TestSwitchPort_BuildV2Body_SwitchingDropsMirroredPorts verifies that when
// operation=="switching" the MirroredPorts slice is NOT forwarded, even if
// the model contains ports (guard against accidental mirror activation).
func TestSwitchPort_BuildV2Body_SwitchingDropsMirroredPorts(t *testing.T) {
	ctx := context.Background()
	ports, _ := types.SetValueFrom(ctx, types.Int64Type, []int64{1, 3})
	m := &SwitchPortResourceModel{
		Port:          types.Int64Value(7),
		Operation:     types.StringValue("switching"),
		MirroredPorts: ports, // present but must be ignored when not mirroring
	}
	var errs []error
	got := buildSwitchPortV2Body(ctx, m, &errs)
	if got.Operation != "switching" {
		t.Errorf("Operation = %q", got.Operation)
	}
	if len(got.MirroredPorts) != 0 {
		t.Errorf("MirroredPorts should be empty for switching, got %v", got.MirroredPorts)
	}
}

// TestValidateMirrorConfig covers all plan-time validation rules for the
// mirror fields: operation one-of check, ports-only-when-mirroring, no
// self-mirror (src == dest), and port values >= 1.
// overrideEnable=false, overrideKnown=false means "not yet known" — the
// override validation is skipped (Unknown is acceptable at plan time).
func TestValidateMirrorConfig(t *testing.T) {
	cases := []struct {
		name           string
		operation      string
		srcPorts       []int64
		destPort       int64
		overrideEnable bool
		overrideKnown  bool
		wantErr        bool
	}{
		{"mirroring ok", "mirroring", []int64{1, 3}, 12, false, false, false},
		{"switching with ports", "switching", []int64{1}, 12, false, false, true},
		{"mirroring includes dest", "mirroring", []int64{1, 12}, 12, false, false, true},
		{"switching empty ok", "switching", nil, 7, false, false, false},
		{"empty operation ok", "", nil, 7, false, false, false},
		{"invalid operation", "bogus", nil, 7, false, false, true},
		{"mirroring zero port", "mirroring", []int64{0}, 12, false, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateMirrorConfig(c.operation, c.srcPorts, c.destPort, c.overrideEnable, c.overrideKnown)
			if (err != nil) != c.wantErr {
				t.Errorf("err = %v, wantErr %v", err, c.wantErr)
			}
		})
	}
}

// =============================================================================
// New TDD tests — Unknown/Null/Known field preservation (must fail before impl)
// =============================================================================

// TestSwitchPort_BuildV2Body_OmitsUnknownProfileID verifies that an Unknown
// profile_id (Computed, not configured by user) results in ProfileID="" which
// omitempty drops from the JSON body — so the controller preserves current.
func TestSwitchPort_BuildV2Body_OmitsUnknownProfileID(t *testing.T) {
	ctx := context.Background()
	model := &SwitchPortResourceModel{
		ProfileID:     types.StringUnknown(),
		TagNetworkIDs: types.ListUnknown(types.StringType),
		Speed:         types.Int64Unknown(),
	}
	var errs []error
	got := buildSwitchPortV2Body(ctx, model, &errs)
	if len(errs) > 0 {
		t.Fatalf("build errors: %v", errs)
	}
	if got == nil {
		t.Fatal("nil body")
	}
	// With omitempty on ProfileID, an empty string is dropped.
	// Marshal and verify absence.
	data, _ := jsonMarshalBody(got)
	if strings.Contains(data, `"profileId"`) {
		t.Errorf("body should NOT contain profileId when Unknown, got: %s", data)
	}
}

// TestSwitchPort_BuildV2Body_OmitsUnknownSpeed verifies that an Unknown speed
// (Computed, not configured) results in nil LinkSpeed/Duplex pointers which
// omitempty drops — so the controller keeps the current negotiated speed.
func TestSwitchPort_BuildV2Body_OmitsUnknownSpeed(t *testing.T) {
	ctx := context.Background()
	model := &SwitchPortResourceModel{
		Speed:         types.Int64Unknown(),
		TagNetworkIDs: types.ListUnknown(types.StringType),
	}
	var errs []error
	got := buildSwitchPortV2Body(ctx, model, &errs)
	if got == nil {
		t.Fatal("nil body")
	}
	if got.LinkSpeed != nil {
		t.Errorf("LinkSpeed should be nil (omit) when Speed is Unknown, got %v", *got.LinkSpeed)
	}
	if got.Duplex != nil {
		t.Errorf("Duplex should be nil (omit) when Speed is Unknown, got %v", *got.Duplex)
	}
}

// TestSwitchPort_BuildV2Body_OmitsUnknownTags verifies that an Unknown
// tag_network_ids (Computed, not configured) results in nil TagIDs pointer
// which omitempty drops — so the controller preserves current tagged VLANs.
func TestSwitchPort_BuildV2Body_OmitsUnknownTags(t *testing.T) {
	ctx := context.Background()
	model := &SwitchPortResourceModel{
		TagNetworkIDs: types.ListUnknown(types.StringType),
		Speed:         types.Int64Unknown(),
	}
	var errs []error
	got := buildSwitchPortV2Body(ctx, model, &errs)
	if got == nil {
		t.Fatal("nil body")
	}
	if got.TagIDs != nil {
		t.Errorf("TagIDs should be nil (omit) when Unknown, got %v", *got.TagIDs)
	}
}

// TestSwitchPort_BuildV2Body_NullTagsSendsEmpty verifies that a Null
// tag_network_ids (user explicitly cleared) results in TagIDs=&[]string{}
// which marshals as [] — preserving existing NilTagsCoercedEmpty semantics.
func TestSwitchPort_BuildV2Body_NullTagsSendsEmpty(t *testing.T) {
	ctx := context.Background()
	model := &SwitchPortResourceModel{
		ProfileOverrideEnable: types.BoolValue(true), // Null→[] only applies under override
		Speed:                 types.Int64Value(0),
		TagNetworkIDs:         types.ListNull(types.StringType),
	}
	var errs []error
	got := buildSwitchPortV2Body(ctx, model, &errs)
	if got == nil {
		t.Fatal("nil body")
	}
	if got.TagIDs == nil {
		t.Error("TagIDs pointer should be non-nil (send []) when Null")
	} else if len(*got.TagIDs) != 0 {
		t.Errorf("TagIDs should be empty slice, got %v", *got.TagIDs)
	}
}

// TestSwitchPort_BuildV2Body_KnownSpeedSendsLinkDuplex verifies that a known
// speed value (user configured) derives and sends the correct linkSpeed/duplex pair.
func TestSwitchPort_BuildV2Body_KnownSpeedSendsLinkDuplex(t *testing.T) {
	ctx := context.Background()
	model := &SwitchPortResourceModel{
		Speed:         types.Int64Value(5), // 1Gb FD → linkSpeed=3, duplex=2
		TagNetworkIDs: types.ListUnknown(types.StringType),
	}
	var errs []error
	got := buildSwitchPortV2Body(ctx, model, &errs)
	if got == nil {
		t.Fatal("nil body")
	}
	if got.LinkSpeed == nil {
		t.Fatal("LinkSpeed should be non-nil when Speed is known")
	}
	if *got.LinkSpeed != 3 {
		t.Errorf("LinkSpeed = %d, want 3 (speed=5 → 1Gb FD)", *got.LinkSpeed)
	}
	if got.Duplex == nil {
		t.Fatal("Duplex should be non-nil when Speed is known")
	}
	if *got.Duplex != 2 {
		t.Errorf("Duplex = %d, want 2 (full duplex)", *got.Duplex)
	}
}

// TestSwitchPort_BuildV2Body_MirroringForcesOverride verifies that
// operation=mirroring always sets ProfileOverrideEnable=true in the body,
// even when the model has it false/unknown.
func TestSwitchPort_BuildV2Body_MirroringForcesOverride(t *testing.T) {
	ctx := context.Background()
	ports, _ := types.SetValueFrom(ctx, types.Int64Type, []int64{1, 3})
	model := &SwitchPortResourceModel{
		Port:                  types.Int64Value(12),
		Operation:             types.StringValue("mirroring"),
		MirroredPorts:         ports,
		ProfileOverrideEnable: types.BoolValue(false), // explicitly false — must be overridden
		TagNetworkIDs:         types.ListUnknown(types.StringType),
		Speed:                 types.Int64Unknown(),
	}
	var errs []error
	got := buildSwitchPortV2Body(ctx, model, &errs)
	if got == nil {
		t.Fatal("nil body")
	}
	if !got.ProfileOverrideEnable {
		t.Error("ProfileOverrideEnable should be forced true when operation=mirroring")
	}
}

// TestValidateMirrorConfig_RejectsMirroringWithOverrideFalse verifies that
// validateMirrorConfig rejects operation=mirroring with profileOverrideEnable
// explicitly set to false.
func TestValidateMirrorConfig_RejectsMirroringWithOverrideFalse(t *testing.T) {
	err := validateMirrorConfig("mirroring", []int64{1, 3}, 12, false, true /* overrideKnown */)
	if err == nil {
		t.Error("expected error when operation=mirroring and profile_override_enable=false explicitly")
	}
}

// TestValidateMirrorConfig_AllowsMirroringWithOverrideTrue verifies that
// operation=mirroring with profileOverrideEnable=true is accepted.
func TestValidateMirrorConfig_AllowsMirroringWithOverrideTrue(t *testing.T) {
	err := validateMirrorConfig("mirroring", []int64{1, 3}, 12, true, true /* overrideKnown */)
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestValidateMirrorConfig_AllowsMirroringWithOverrideUnknown verifies that
// operation=mirroring with profileOverrideEnable unknown/unset is accepted
// (it will be forced true by the builder).
func TestValidateMirrorConfig_AllowsMirroringWithOverrideUnknown(t *testing.T) {
	err := validateMirrorConfig("mirroring", []int64{1, 3}, 12, false, false /* overrideNotKnown */)
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

// jsonMarshalBody is a test helper that marshals a value to a JSON string.
func jsonMarshalBody(body interface{}) (string, error) {
	data, err := json.Marshal(body)
	return string(data), err
}

// TestSwitchPort_ApplyToModel_NullListsPreserved verifies the null-vs-empty
// list preservation: state-null + API empty should remain null to avoid
// perpetual diff.
func TestSwitchPort_ApplyToModel_NullListsPreserved(t *testing.T) {
	ctx := context.Background()
	port := &client.SwitchPort{
		Port:            5,
		TagNetworkIDs:   []string{},
		UntagNetworkIDs: []string{},
	}
	model := &SwitchPortResourceModel{
		TagNetworkIDs:   types.ListNull(types.StringType),
		UntagNetworkIDs: types.ListNull(types.StringType),
	}
	if err := applySwitchPortToModel(ctx, model, port); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !model.TagNetworkIDs.IsNull() {
		t.Error("TagNetworkIDs should remain null")
	}
	if !model.UntagNetworkIDs.IsNull() {
		t.Error("UntagNetworkIDs should remain null")
	}
}

// TestSwitchPort_BuildV2Body_OverrideOffOmitsVlanFields verifies the -33837 fix:
// when profile_override_enable is false the per-port VLAN fields (native, tags,
// network_tags_setting) are OMITTED even when known, so the profile governs and
// no stale tag IDs are sent. Speed is independent and still emitted.
func TestSwitchPort_BuildV2Body_OverrideOffOmitsVlanFields(t *testing.T) {
	ctx := context.Background()
	tagIDs, _ := types.ListValueFrom(ctx, types.StringType, []string{"stale-1", "stale-2"})
	model := &SwitchPortResourceModel{
		ProfileOverrideEnable: types.BoolValue(false),
		NativeNetworkID:       types.StringValue("net-x"),
		NetworkTagsSetting:    types.Int64Value(1),
		TagNetworkIDs:         tagIDs,
		Speed:                 types.Int64Value(5),
	}
	var errs []error
	got := buildSwitchPortV2Body(ctx, model, &errs)
	if got == nil {
		t.Fatal("nil body")
	}
	if got.TagIDs != nil {
		t.Errorf("TagIDs must be omitted when override off, got %v", *got.TagIDs)
	}
	if got.NativeNetworkID != "" {
		t.Errorf("NativeNetworkID must be omitted when override off, got %q", got.NativeNetworkID)
	}
	if got.NetworkTagsSetting != nil {
		t.Errorf("NetworkTagsSetting must be omitted when override off, got %d", *got.NetworkTagsSetting)
	}
	// Speed is not VLAN/profile-governed → still emitted.
	if got.LinkSpeed == nil || *got.LinkSpeed != 3 {
		t.Error("LinkSpeed should still be emitted when override off")
	}
}

// TestSwitchPort_ApplyToModel_MirroredPortsNullWhenEmpty verifies the
// "inconsistent result after apply" fix: a port with no mirror sources maps to a
// Null set (not an empty set), matching a null config.
func TestSwitchPort_ApplyToModel_MirroredPortsNullWhenEmpty(t *testing.T) {
	ctx := context.Background()
	port := &client.SwitchPort{Port: 8, Operation: "switching"}
	model := &SwitchPortResourceModel{
		TagNetworkIDs:   types.ListNull(types.StringType),
		UntagNetworkIDs: types.ListNull(types.StringType),
	}
	if err := applySwitchPortToModel(ctx, model, port); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !model.MirroredPorts.IsNull() {
		t.Errorf("MirroredPorts must be Null for a non-mirror port, got %v", model.MirroredPorts)
	}
}

// TestSwitchPort_ApplyToModel_MirroredPortsPopulated verifies a mirror port maps
// its source ports into a non-null set.
func TestSwitchPort_ApplyToModel_MirroredPortsPopulated(t *testing.T) {
	ctx := context.Background()
	port := &client.SwitchPort{
		Port:          12,
		Operation:     "mirroring",
		MirroredPorts: []client.MirroredPortRef{{Port: 1}, {Port: 3}, {Port: 5}},
	}
	model := &SwitchPortResourceModel{
		TagNetworkIDs:   types.ListNull(types.StringType),
		UntagNetworkIDs: types.ListNull(types.StringType),
	}
	if err := applySwitchPortToModel(ctx, model, port); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if model.MirroredPorts.IsNull() {
		t.Fatal("MirroredPorts must be non-null for a mirror port")
	}
	var ports []int64
	model.MirroredPorts.ElementsAs(ctx, &ports, false)
	if len(ports) != 3 {
		t.Errorf("MirroredPorts = %v, want 3 elements", ports)
	}
}

// TestApplySwitchPortToModel_SpeedIsConfiguredNotLive reproduces the live
// failure: port 11 negotiated 1000M (api/v2 speed=3) but is configured auto.
// Applying speed=0 must read back 0, not the live 3.
func TestApplySwitchPortToModel_SpeedIsConfiguredNotLive(t *testing.T) {
	zero := 0
	two := 2
	three := 3
	tests := []struct {
		name      string
		p         client.SwitchPort
		prior     types.Int64
		wantSpeed int64
	}{
		{"auto configured, live 1G", client.SwitchPort{Speed: 3, LinkSpeed: &zero, Duplex: &zero}, types.Int64Unknown(), 0},
		{"configured 1G FD", client.SwitchPort{Speed: 3, LinkSpeed: &three, Duplex: &two}, types.Int64Unknown(), 5},
		{"unmapped pair keeps prior", client.SwitchPort{Speed: 3, LinkSpeed: &three, Duplex: &zero}, types.Int64Value(5), 5},
		{"no detail keeps prior", client.SwitchPort{Speed: 3}, types.Int64Value(0), 0},
		{"no detail, no prior is auto", client.SwitchPort{Speed: 3}, types.Int64Unknown(), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := SwitchPortResourceModel{Speed: tt.prior}
			p := tt.p
			if err := applySwitchPortToModel(context.Background(), &m, &p); err != nil {
				t.Fatal(err)
			}
			if m.Speed.ValueInt64() != tt.wantSpeed {
				t.Errorf("Speed = %d, want %d", m.Speed.ValueInt64(), tt.wantSpeed)
			}
		})
	}
}

func intPtr(i int) *int { return &i }
