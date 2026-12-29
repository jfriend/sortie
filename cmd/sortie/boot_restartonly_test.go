package main

import (
	"slices"
	"testing"
)

func TestRestartOnlyShadowedKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                                  string
		portSet, hostSet, levelSet, formatSet bool
		want                                  []string
	}{
		{name: "no flags set", want: nil},
		{name: "port flag", portSet: true, want: []string{"server.port"}},
		{name: "host flag", hostSet: true, want: []string{"server.host"}},
		{name: "level flag", levelSet: true, want: []string{"logging.level"}},
		{name: "format flag", formatSet: true, want: []string{"logging.format"}},
		{
			name:    "all flags",
			portSet: true, hostSet: true, levelSet: true, formatSet: true,
			want: []string{"server.port", "server.host", "logging.level", "logging.format"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := restartOnlyShadowedKeys(tt.portSet, tt.hostSet, tt.levelSet, tt.formatSet)
			if !slices.Equal(got, tt.want) {
				t.Errorf("restartOnlyShadowedKeys = %v, want %v", got, tt.want)
			}
		})
	}
}
