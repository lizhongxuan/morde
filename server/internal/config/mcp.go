package config

import (
	"fmt"
	"strings"
)

type MCP struct {
	Enabled                 bool   `yaml:"enabled"`
	MaxOutputBytes          int    `yaml:"max_output_bytes"`
	ScreenshotMaxWidth      int    `yaml:"screenshot_max_width"`
	GitHubOAuthClientID     string `yaml:"github_oauth_client_id"`
	GitHubOAuthClientSecret string `yaml:"github_oauth_client_secret"`
}

func (m *MCP) setDefaults() {
	*m = MCP{Enabled: true, MaxOutputBytes: 65536, ScreenshotMaxWidth: 1280}
}

func (m MCP) validate() error {
	if m.MaxOutputBytes <= 0 {
		return fmt.Errorf("mcp.max_output_bytes must be positive")
	}
	if m.ScreenshotMaxWidth <= 0 {
		return fmt.Errorf("mcp.screenshot_max_width must be positive")
	}
	if (m.GitHubOAuthClientID == "") != (m.GitHubOAuthClientSecret == "") ||
		len(m.GitHubOAuthClientID) > 2048 || len(m.GitHubOAuthClientSecret) > 4096 ||
		strings.ContainsAny(m.GitHubOAuthClientID+m.GitHubOAuthClientSecret, " \t\r\n\x00") {
		return fmt.Errorf("mcp GitHub OAuth client ID and secret must be valid and configured together")
	}
	return nil
}
