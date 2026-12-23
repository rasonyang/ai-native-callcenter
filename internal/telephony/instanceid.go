// SPDX-License-Identifier: Apache-2.0

package telephony

import (
	"encoding/xml"
	"fmt"
)

// DefaultSwitchInstanceID is the name mod_callcenter writes on the callers it
// queues when callcenter.conf sets no cc-instance-id.
const DefaultSwitchInstanceID = "single_box"

// ParseSwitchInstanceID reads cc-instance-id out of the XML `xml_locate`
// returns for callcenter.conf. A param that is missing or empty is
// DefaultSwitchInstanceID.
func ParseSwitchInstanceID(conf string) (string, error) {
	var doc struct {
		XMLName xml.Name `xml:"configuration"`
		Name    string   `xml:"name,attr"`
		Params  []struct {
			Name  string `xml:"name,attr"`
			Value string `xml:"value,attr"`
		} `xml:"settings>param"`
	}
	if err := xml.Unmarshal([]byte(conf), &doc); err != nil {
		return "", fmt.Errorf("the reply is not callcenter.conf XML: %w", err)
	}
	if doc.Name != "callcenter.conf" {
		return "", fmt.Errorf("the reply is configuration %q, not callcenter.conf", doc.Name)
	}
	for _, p := range doc.Params {
		if p.Name == "cc-instance-id" && p.Value != "" {
			return p.Value, nil
		}
	}
	return DefaultSwitchInstanceID, nil
}

// SwitchInstanceID reads the switch's configured cc-instance-id over ESL (see
// CallcenterConf).
func (a *Adapter) SwitchInstanceID() (string, error) {
	conf, err := a.CallcenterConf()
	if err != nil {
		return "", err
	}
	return ParseSwitchInstanceID(conf)
}
