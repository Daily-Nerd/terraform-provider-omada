package client

import (
	"fmt"
	"strings"
)

// SwitchSpeed is the single owner of the switch port speed vocabulary.
//
// Two enums exist on the wire (openapi/v1 and api/v2, confirmed against a live
// SG3218XP-M2 and its portSpeedCap):
//
//	linkSpeed: 0=auto 1=10M 2=100M 3=1000M 4=2.5G 5=10G
//	duplex:    0=auto 1=half 2=full
//
// The Terraform `speed` attribute is a single configured code that names one
// (linkSpeed, duplex) pair. Schema text, reads and writes all derive from the
// table below; nothing else may restate the mapping.
type SwitchSpeed struct {
	Code      int
	LinkSpeed int
	Duplex    int
	Label     string
}

// SwitchSpeeds is ordered by Code.
var SwitchSpeeds = []SwitchSpeed{
	{0, 0, 0, "auto-negotiate"},
	{1, 1, 1, "10Mb HD"},
	{2, 1, 2, "10Mb FD"},
	{3, 2, 1, "100Mb HD"},
	{4, 2, 2, "100Mb FD"},
	{5, 3, 2, "1Gb FD"},
	{6, 4, 2, "2.5Gb FD"},
	{7, 5, 2, "10Gb FD"},
}

// SpeedToLinkDuplex translates a Terraform speed code to the wire
// (linkSpeed, duplex) pair. Unknown codes fall back to (0,0) auto-negotiate.
func SpeedToLinkDuplex(speed int) (linkSpeed, duplex int) {
	for _, e := range SwitchSpeeds {
		if e.Code == speed {
			return e.LinkSpeed, e.Duplex
		}
	}
	return 0, 0
}

// LinkDuplexToSpeed is the inverse of SpeedToLinkDuplex. ok is false when the
// pair has no speed code (for example 1000M with auto duplex).
func LinkDuplexToSpeed(linkSpeed, duplex int) (code int, ok bool) {
	for _, e := range SwitchSpeeds {
		if e.LinkSpeed == linkSpeed && e.Duplex == duplex {
			return e.Code, true
		}
	}
	return 0, false
}

// LinkSpeedNames names the wire linkSpeed enum, indexed by value. It describes
// the live link speed that api/v2 reports in `speed` and portStatus.linkSpeed.
var LinkSpeedNames = []string{"auto", "10M", "100M", "1000M", "2.5G", "10G"}

// SpeedCodeDescription renders SwitchSpeeds for schema documentation.
func SpeedCodeDescription() string {
	parts := make([]string, len(SwitchSpeeds))
	for i, e := range SwitchSpeeds {
		parts[i] = fmt.Sprintf("%d=%s", e.Code, e.Label)
	}
	return strings.Join(parts, ", ")
}

// LinkSpeedEnumDescription renders LinkSpeedNames for schema documentation.
func LinkSpeedEnumDescription() string {
	parts := make([]string, len(LinkSpeedNames))
	for i, n := range LinkSpeedNames {
		parts[i] = fmt.Sprintf("%d=%s", i, n)
	}
	return strings.Join(parts, ", ")
}
