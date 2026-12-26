package app

import (
	"bytes"
	"testing"

	"github.com/kerolt/clashctl-go/internal/assets"
	"github.com/kerolt/clashctl-go/internal/output"
)

func TestUpgradeHelp(t *testing.T) {
	stderr := &bytes.Buffer{}
	application := &App{Printer: output.New(&bytes.Buffer{}, stderr)}

	if err := application.upgrade(t.Context(), []string{"--help"}); err != nil {
		t.Fatalf("upgrade(--help) error = %v", err)
	}
	if !bytes.Contains(stderr.Bytes(), []byte("Usage of upgrade:")) {
		t.Fatalf("upgrade help missing usage:\n%s", stderr.String())
	}
}

func TestParseUpgradeArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    upgradeOptions
		wantErr bool
	}{
		{
			name: "default release channel",
			args: nil,
			want: upgradeOptions{channel: assets.KernelReleaseChannel},
		},
		{
			name: "alpha channel",
			args: []string{"-a"},
			want: upgradeOptions{channel: assets.KernelAlphaChannel},
		},
		{
			name: "release channel with proxy and version",
			args: []string{"-r", "--gh-proxy", "https://ghfast.top/", "--version", "v1.19.25"},
			want: upgradeOptions{
				channel: assets.KernelReleaseChannel,
				ghProxy: "https://ghfast.top/",
				version: "v1.19.25",
			},
		},
		{
			name: "verbose",
			args: []string{"-v"},
			want: upgradeOptions{channel: assets.KernelReleaseChannel, verbose: true},
		},
		{
			name:    "conflicting channels",
			args:    []string{"-r", "-a"},
			wantErr: true,
		},
		{
			name:    "positional argument",
			args:    []string{"v1.19.25"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			application := &App{Printer: output.New(&bytes.Buffer{}, &bytes.Buffer{})}
			got, err := application.parseUpgradeArgs(tt.args)
			if tt.wantErr {
				if err == nil {
					t.Fatal("parseUpgradeArgs() error = nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("parseUpgradeArgs() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("parseUpgradeArgs() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
