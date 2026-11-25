package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
)

func TestAcceptSingleDashConfig(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{name: "empty", in: nil, want: nil},
		{
			name: "long flag unchanged",
			in:   []string{"ergotime-server", "--config", "a.yaml"},
			want: []string{"ergotime-server", "--config", "a.yaml"},
		},
		{
			name: "single dash flag",
			in:   []string{"ergotime-server", "-config", "/etc/ergotime/config.yaml"},
			want: []string{"ergotime-server", "--config", "/etc/ergotime/config.yaml"},
		},
		{
			name: "single dash equals",
			in:   []string{"ergotime-server", "-config=/etc/ergotime/config.yaml"},
			want: []string{"ergotime-server", "--config=/etc/ergotime/config.yaml"},
		},
		{
			name: "short flag unchanged",
			in:   []string{"ergotime-server", "-c", "a.yaml"},
			want: []string{"ergotime-server", "-c", "a.yaml"},
		},
		{
			name: "program name is not rewritten",
			in:   []string{"-config", "-config", "a.yaml"},
			want: []string{"-config", "--config", "a.yaml"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := acceptSingleDashConfig(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestVersionFlagPrintsVersion(t *testing.T) {
	var cli CLI
	var stdout strings.Builder
	parser, err := kong.New(&cli,
		kong.Name("ergotime-server"),
		kong.Writers(&stdout, &stdout),
		kong.Vars{"version": "1.2.3+test"},
	)
	if err != nil {
		t.Fatal(err)
	}
	parser.Exit = func(int) {}
	_, err = parser.Parse([]string{"--version"})
	if !strings.Contains(stdout.String(), "1.2.3+test\n") {
		t.Fatalf("stdout %q, parse err %v", stdout.String(), err)
	}
}
