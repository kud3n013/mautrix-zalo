// mautrix-zalo - A Matrix-Zalo puppeting bridge.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	_ "embed"
	"strings"
	"text/template"

	up "go.mau.fi/util/configupgrade"
	"gopkg.in/yaml.v3"
)

// Config is the network: section only. Homeserver, appservice, encryption,
// and logging belong to the bridgev2 framework config.
type Config struct {
	DisplaynameTemplate string `yaml:"displayname_template"`
	PollIntervalSeconds int    `yaml:"poll_interval_seconds"`

	displaynameTemplate *template.Template `yaml:"-"`
}

//go:embed example-config.yaml
var ExampleConfig string

type umConfig Config

func (c *Config) UnmarshalYAML(node *yaml.Node) error {
	if err := node.Decode((*umConfig)(c)); err != nil {
		return err
	}
	return c.PostProcess()
}

func (c *Config) PostProcess() error {
	parsed, err := template.New("displayname").Parse(c.DisplaynameTemplate)
	if err != nil {
		return err
	}
	c.displaynameTemplate = parsed
	return nil
}

// DisplaynameParams are the variables available to displayname_template.
type DisplaynameParams struct {
	DisplayName string
	UserID      string
}

func (c *Config) FormatDisplayname(displayName, userID string) string {
	if c == nil || c.displaynameTemplate == nil {
		if displayName != "" {
			return displayName
		}
		return userID
	}
	var buf strings.Builder
	err := c.displaynameTemplate.Execute(&buf, DisplaynameParams{
		DisplayName: displayName,
		UserID:      userID,
	})
	if err != nil {
		if displayName != "" {
			return displayName
		}
		return userID
	}
	return buf.String()
}

func upgradeConfig(helper up.Helper) {
	helper.Copy(up.Str, "displayname_template")
	helper.Copy(up.Int, "poll_interval_seconds")
}

func (z *ZaloConnector) GetConfig() (example string, data any, upgrader up.Upgrader) {
	return ExampleConfig, &z.Config, &up.StructUpgrader{
		SimpleUpgrader: up.SimpleUpgrader(upgradeConfig),
		Blocks:         [][]string{},
		Base:           ExampleConfig,
	}
}
