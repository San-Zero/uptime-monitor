package main

import "testing"

func TestParse(t *testing.T) {
	tests := []struct {
		args    []string
		command string
		version int
		wantErr bool
	}{
		{args: []string{"up"}, command: "up"},
		{args: []string{"version"}, command: "version"},
		{args: []string{"force", "1"}, command: "force", version: 1},
		{args: []string{"force", "-1"}, command: "force", version: -1},
		{args: nil, wantErr: true},
		{args: []string{"down"}, wantErr: true},
		{args: []string{"up", "1"}, wantErr: true},
		{args: []string{"force"}, wantErr: true},
		{args: []string{"force", "0"}, wantErr: true},
		{args: []string{"force", "-2"}, wantErr: true},
		{args: []string{"force", "x"}, wantErr: true},
	}
	for _, tt := range tests {
		command, version, err := parse(tt.args)
		if command != tt.command || version != tt.version || (err != nil) != tt.wantErr {
			t.Errorf("parse(%q) = %q, %d, %v", tt.args, command, version, err)
		}
	}
}
