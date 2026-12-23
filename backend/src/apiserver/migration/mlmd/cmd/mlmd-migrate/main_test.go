// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

func TestHelpDescribesMigrationPrerequisites(t *testing.T) {
	var output bytes.Buffer
	require.NoError(t, runTestCLI(t, &output, "--help"))
	for _, want := range []string{"planned maintenance window", "back up the KFP database", "-mysql-dsn"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("help does not contain %q", want)
		}
	}
}

func TestRunRejectsUnsafeConnections(t *testing.T) {
	const localDSN = "operator@tcp(127.0.0.1:3306)/kfp"
	dsnFile := writeCredentialTestFile(t, localDSN+"\n")
	headerFile := writeCredentialTestFile(t, "authorization: synthetic-token\n")
	tests := []struct {
		name string
		args []string
		want string
		hide string
	}{
		{
			name: "remote MySQL without TLS",
			args: []string{"validate", "--mysql-dsn=operator@tcp(192.0.2.1:3306)/kfp",
				"--mlmd-address=127.0.0.1:1", "--mlmd-tls", "--mlmd-header=invalid"},
			want: "remote MySQL requires verified TLS",
		},
		{
			name: "MLMD headers without TLS",
			args: []string{"validate", "--mysql-dsn=" + localDSN, "--mlmd-address=127.0.0.1:1",
				"--mlmd-header=authorization:synthetic-token", "--mlmd-header=invalid"},
			want: "require --mlmd-tls",
			hide: "synthetic-token",
		},
		{
			name: "DSN file reaches header validation",
			args: []string{"validate", "--mysql-dsn-file=" + dsnFile, "--mlmd-address=127.0.0.1:1",
				"--mlmd-tls", "--mlmd-header=invalid"},
			want: "invalid --mlmd-header",
		},
		{
			name: "header flags are mutually exclusive",
			args: []string{"validate", "--mysql-dsn=" + localDSN, "--mlmd-address=127.0.0.1:1",
				"--mlmd-header=invalid", "--mlmd-header-file=" + headerFile},
			want: "mutually exclusive",
			hide: "synthetic-token",
		},
		{
			name: "DSN parser diagnostics omit values",
			args: []string{"--check-capacity", "--available-disk-bytes=1", "--mlmd-database-bytes=1", "--mysql-dsn=" + localDSN +
				"?allowFallbackToPlaintext=synthetic-secret"},
			want: "invalid MySQL DSN",
			hide: "synthetic-secret",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := runTestCLI(t, io.Discard, tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("run() = %v, want error containing %q", err, tt.want)
			}
			if err != nil && tt.hide != "" && strings.Contains(err.Error(), tt.hide) {
				t.Error("run() error exposed a credential input value")
			}
		})
	}
}

func TestRunValidatesCapacityOptions(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"read-only check without measurements", []string{"--check-capacity"}, "supply positive values for both"},
		{"available bytes alone", []string{"--available-disk-bytes=1"}, "supply positive values for both"},
		{"MLMD bytes alone", []string{"--mlmd-database-bytes=1"}, "supply positive values for both"},
		{"legacy bytes alone", []string{"--legacy-tasks-bytes=1"}, "supply positive values for both"},
		{"zero byte count", []string{"--available-disk-bytes=1", "--mlmd-database-bytes=0"}, "supply positive values for both"},
		{"explicit zero byte counts", []string{"--available-disk-bytes=0", "--mlmd-database-bytes=0"}, "supply positive values for both"},
		{"skip and read-only check", []string{"--skip-capacity-check", "--check-capacity"}, "cannot be combined"},
		{"skip and supplied budget", []string{"--skip-capacity-check", "--available-disk-bytes=0"}, "cannot be combined"},
		{"skip and supplied legacy size", []string{"--skip-capacity-check", "--legacy-tasks-bytes=1"}, "cannot be combined"},
		{"cutover without measurements", []string{"check-cutover-capacity"}, "pass --skip-capacity-check"},
		{"cutover without measurements or waiver", []string{"check-cutover-capacity", "--skip-capacity-check=false"}, "pass --skip-capacity-check"},
		{"cutover with partial measurements", []string{"check-cutover-capacity", "--available-disk-bytes=1"}, "supply positive values for both"},
		{"cutover with a waiver and measurements", []string{"check-cutover-capacity", "--skip-capacity-check", "--available-disk-bytes=1"}, "cannot be combined"},
		{"cutover with another check mode", []string{"check-cutover-capacity", "--skip-capacity-check", "--gate-only"}, "cannot be combined with another check mode"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := runTestCLI(t, io.Discard, tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("run() = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestCutoverCapacityAcceptsExplicitWaiver(t *testing.T) {
	require.NoError(t, runTestCLI(t, io.Discard, "check-cutover-capacity", "--skip-capacity-check",
		"--mysql-dsn=operator@tcp(127.0.0.1:1)/kfp"))
}

func TestCapacityCheckRequiresVerifiedMySQLTLS(t *testing.T) {
	mysql.RegisterDialContext("tcp", func(context.Context, string) (net.Conn, error) {
		t.Error("capacity check tried to dial before validating MySQL TLS")
		return nil, errors.New("unexpected MySQL dial")
	})
	t.Cleanup(func() { mysql.DeregisterDialContext("tcp") })

	err := runTestCLI(t, io.Discard, "--check-capacity", "--available-disk-bytes=1", "--mlmd-database-bytes=1",
		"--mysql-dsn=operator@tcp(192.0.2.1:3306)/kfp")
	if err == nil || !strings.Contains(err.Error(), "remote MySQL requires verified TLS") {
		t.Errorf("run() = %v, want an error requiring verified MySQL TLS", err)
	}
}

func TestMySQLConfigTransport(t *testing.T) {
	tests := []struct {
		name       string
		dsn        string
		serverName string
		wantError  bool
	}{
		{name: "default loopback", dsn: "operator@/kfp"},
		{name: "IPv4 loopback", dsn: "operator@tcp(127.0.0.2:3306)/kfp"},
		{name: "IPv6 loopback", dsn: "operator@tcp6([::1]:3306)/kfp"},
		{name: "mapped loopback", dsn: "operator@tcp([::ffff:127.0.0.1]:3306)/kfp"},
		{name: "socket", dsn: "operator@unix(/var/run/mysql.sock)/kfp"},
		{name: "remote hostname", dsn: "operator@tcp(mysql.example.net)/kfp?tls=true", serverName: "mysql.example.net"},
		{name: "remote IPv4", dsn: "operator@tcp4(192.0.2.1:3306)/kfp?tls=true", serverName: "192.0.2.1"},
		{name: "remote IPv6", dsn: "operator@tcp6([2001:db8::1]:3306)/kfp?tls=true", serverName: "2001:db8::1"},
		{name: "localhost hostname", dsn: "operator@tcp(localhost:3306)/kfp", wantError: true},
		{name: "TLS omitted", dsn: "operator@tcp(192.0.2.1:3306)/kfp", wantError: true},
		{name: "TLS disabled", dsn: "operator@tcp(192.0.2.1:3306)/kfp?tls=false", wantError: true},
		{name: "skip verification", dsn: "operator@tcp(192.0.2.1:3306)/kfp?tls=skip-verify", wantError: true},
		{name: "preferred TLS", dsn: "operator@tcp(192.0.2.1:3306)/kfp?tls=preferred", wantError: true},
		{name: "explicit fallback", dsn: "operator@tcp(192.0.2.1:3306)/kfp?tls=true&allowFallbackToPlaintext=true", wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := mysqlConfig(tt.dsn, "")
			if tt.wantError {
				if err == nil || !strings.Contains(err.Error(), "remote MySQL requires verified TLS") {
					t.Errorf("mysqlConfig() error = %v, want verified TLS error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.serverName != "" && (config.TLS == nil || config.TLS.InsecureSkipVerify ||
				config.TLS.ServerName != tt.serverName || config.AllowFallbackToPlaintext) {
				t.Error("mysqlConfig() did not retain verified TLS for the expected server")
			}
		})
	}
}

func TestCredentialFiles(t *testing.T) {
	const dsn = "operator: synthetic:@password @tcp(127.0.0.1:3306)/kfp"
	dsnFile := writeCredentialTestFile(t, dsn+"\r\n")
	link := filepath.Join(t.TempDir(), "mounted-secret")
	if err := os.Symlink(dsnFile, link); err != nil {
		t.Fatal(err)
	}
	config, err := mysqlConfig("", link)
	if err != nil {
		t.Fatal(err)
	}
	if config.Passwd != " synthetic:@password " {
		t.Error("MySQL DSN file did not preserve password characters")
	}

	permissive := writeCredentialTestFile(t, dsn)
	if err := os.Chmod(permissive, 0o640); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		dsn  string
		file string
		want string
	}{
		{name: "conflict", dsn: dsn, file: dsnFile, want: "mutually exclusive"},
		{name: "missing", file: filepath.Join(t.TempDir(), "missing"), want: "cannot access --mysql-dsn-file"},
		{name: "directory", file: t.TempDir(), want: "regular file"},
		{name: "permissive", file: permissive, want: "owner-only permissions"},
		{name: "oversized", file: writeCredentialTestFile(t, strings.Repeat("a", 65537)), want: "at most"},
		{name: "multiline", file: writeCredentialTestFile(t, dsn+"\n\n"), want: "exactly one DSN line"},
		{name: "PostgreSQL", file: writeCredentialTestFile(t, "postgresql://operator@db/kfp\n"), want: "PostgreSQL upgrades are unsupported"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := mysqlConfig(tt.dsn, tt.file)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("mysqlConfig() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestMLMDHeaders(t *testing.T) {
	const address = "mlmd.example.net:443"
	inline := headers{"Authorization: synthetic:one", "authorization: synthetic:two"}
	file := writeCredentialTestFile(t, strings.Join(inline, "\r\n\r\n")+"\r\n")
	for _, tt := range []struct {
		name   string
		inline headers
		file   string
	}{
		{name: "inline", inline: inline},
		{name: "file", file: file},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mlmdHeaders(address, true, tt.inline, tt.file)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Get("authorization"), []string{"synthetic:one", "synthetic:two"}) {
				t.Error("MLMD headers did not preserve repeated values and colons")
			}
			if _, err := mlmdHeaders(address, false, tt.inline, tt.file); err == nil ||
				!strings.Contains(err.Error(), "require --mlmd-tls") {
				t.Errorf("mlmdHeaders() error = %v, want TLS requirement", err)
			}
			if _, err := mlmdHeaders("", true, tt.inline, tt.file); err == nil ||
				!strings.Contains(err.Error(), "require --mlmd-address") {
				t.Errorf("mlmdHeaders() error = %v, want address requirement", err)
			}
		})
	}
	for _, endpoint := range []string{"", address} {
		if got, err := mlmdHeaders(endpoint, false, nil, ""); len(got) != 0 || err != nil {
			t.Errorf("header-free plaintext configuration rejected for %q: %v", endpoint, err)
		}
	}
	invalid := writeCredentialTestFile(t, "\nsynthetic-secret\n")
	if _, err := mlmdHeaders(address, true, nil, invalid); err == nil ||
		!strings.Contains(err.Error(), "--mlmd-header-file entry 2") ||
		strings.Contains(err.Error(), "synthetic-secret") {
		t.Error("malformed file header should identify its line without exposing the credential")
	}
}

func runTestCLI(t *testing.T, flagOutput io.Writer, args ...string) error {
	t.Helper()
	t.Setenv("MULTIUSER", "")
	originalArgs, originalFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = originalArgs, originalFlags })
	os.Args = append([]string{"mlmd-migrate"}, args...)
	flag.CommandLine = flag.NewFlagSet("mlmd-migrate", flag.ContinueOnError)
	flag.CommandLine.SetOutput(flagOutput)
	return run()
}

func writeCredentialTestFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReleaseCLIRefusesCutover(t *testing.T) {
	t.Setenv("KFP_MLMD_MYSQL_DSN", "")
	require.ErrorContains(t, runTestCLI(t, io.Discard, "--check-release-eligibility"), "production MLMD migration is disabled")
	require.ErrorContains(t, runTestCLI(t, io.Discard), "production MLMD migration is disabled")
	for _, args := range [][]string{
		{"validate"},
		{"validate", "--source-only"},
		{"--drain-check"},
		{"--gate-only"},
		{"--schedule-inventory"},
		{"check-cutover-capacity", "--skip-capacity-check"},
		{"--check-capacity", "--available-disk-bytes=1", "--mlmd-database-bytes=1"},
	} {
		require.ErrorContains(t, runTestCLI(t, io.Discard, args...), "KFP_MLMD_MYSQL_DSN is required", args)
	}
}

func TestSourceOnlyRequiresValidate(t *testing.T) {
	for _, args := range [][]string{
		{"--source-only"},
		{"--source-only", "--mlmd-address=127.0.0.1:1"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			err := runTestCLI(t, io.Discard, args...)
			require.ErrorContains(t, err, "--source-only requires validate")
		})
	}
}
