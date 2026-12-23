// SPDX-License-Identifier: Apache-2.0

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
	// PhoneSyncOnLogin asks the phone for message history after a new login.
	PhoneSyncOnLogin *bool `yaml:"phone_sync_on_login"`
	// CallStartNotices posts a message in the chat when a Zalo call rings.
	CallStartNotices *bool `yaml:"call_start_notices"`

	// SendReadReceipts tells Zalo what was read in Beeper. Others can see it.
	SendReadReceipts bool `yaml:"send_read_receipts"`
	// SendTyping tells Zalo while this user types. Others can see it.
	SendTyping bool `yaml:"send_typing"`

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

// SyncPhoneOnLogin reports whether a new login should start a phone history
// sync. It defaults to true, matching Zalo PC which offers the sync on login.
func (c *Config) SyncPhoneOnLogin() bool {
	return c == nil || c.PhoneSyncOnLogin == nil || *c.PhoneSyncOnLogin
}

// NotifyCallStart reports whether an incoming call posts a notification. It
// defaults to true, like the same option in mautrix-whatsapp.
func (c *Config) NotifyCallStart() bool {
	return c == nil || c.CallStartNotices == nil || *c.CallStartNotices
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
	helper.Copy(up.Bool, "phone_sync_on_login")
	helper.Copy(up.Bool, "call_start_notices")
	helper.Copy(up.Bool, "send_read_receipts")
	helper.Copy(up.Bool, "send_typing")
}

func (z *ZaloConnector) GetConfig() (example string, data any, upgrader up.Upgrader) {
	return ExampleConfig, &z.Config, &up.StructUpgrader{
		SimpleUpgrader: up.SimpleUpgrader(upgradeConfig),
		Blocks:         [][]string{},
		Base:           ExampleConfig,
	}
}
