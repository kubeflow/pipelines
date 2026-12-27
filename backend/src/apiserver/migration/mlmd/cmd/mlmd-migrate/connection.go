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
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"

	"github.com/go-sql-driver/mysql"
	"google.golang.org/grpc/metadata"
)

func mysqlConfig(dsn, file string) (*mysql.Config, error) {
	if file != "" {
		if dsn != "" {
			return nil, fmt.Errorf("--mysql-dsn and --mysql-dsn-file are mutually exclusive")
		}
		input, err := readCredentialFile("--mysql-dsn-file", file)
		if err != nil {
			return nil, err
		}
		dsn = input
		if line, found := strings.CutSuffix(dsn, "\n"); found {
			dsn = strings.TrimSuffix(line, "\r")
		}
		if dsn == "" || strings.ContainsAny(dsn, "\r\n") {
			return nil, fmt.Errorf("--mysql-dsn-file must contain exactly one DSN line")
		}
	}
	if dsn == "" {
		return nil, fmt.Errorf("provide --mysql-dsn or --mysql-dsn-file")
	}
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		return nil, fmt.Errorf("legacy MLMD migration requires MySQL; PostgreSQL upgrades are unsupported")
	}

	config, err := mysql.ParseDSN(dsn)
	if err != nil {
		// Driver parse errors can include values taken from the DSN.
		return nil, fmt.Errorf("invalid MySQL DSN; check the format and connection options")
	}
	switch config.Net {
	case "unix":
		return config, nil
	case "tcp", "tcp4", "tcp6":
		host, _, err := net.SplitHostPort(config.Addr)
		if err != nil {
			return nil, fmt.Errorf("invalid MySQL TCP address; use host:port")
		}
		// Only IP literals qualify for plaintext. A hostname can resolve to
		// different addresses when the driver connects.
		if ip, err := netip.ParseAddr(host); err == nil && ip.Unmap().IsLoopback() {
			return config, nil
		}
	default:
		return nil, fmt.Errorf("unsupported MySQL network; use TCP or a Unix socket")
	}
	if config.TLS == nil || config.TLS.InsecureSkipVerify || config.TLS.ServerName == "" || config.AllowFallbackToPlaintext {
		return nil, fmt.Errorf("remote MySQL requires verified TLS; set tls=true and disable plaintext fallback")
	}
	return config, nil
}

func mlmdHeaders(address string, useTLS bool, values headers, file string) (metadata.MD, error) {
	option := "--mlmd-header"
	if file != "" {
		if len(values) > 0 {
			return nil, fmt.Errorf("--mlmd-header and --mlmd-header-file are mutually exclusive")
		}
		option = "--mlmd-header-file"
		input, err := readCredentialFile(option, file)
		if err != nil {
			return nil, err
		}
		values = strings.Split(input, "\n")
	}
	if len(values) == 0 {
		return nil, nil
	}
	if address == "" {
		return nil, fmt.Errorf("MLMD headers require --mlmd-address")
	}
	if !useTLS {
		return nil, fmt.Errorf("MLMD headers require --mlmd-tls")
	}

	result := metadata.MD{}
	for i, value := range values {
		if file != "" && strings.TrimSpace(value) == "" {
			continue
		}
		key, content, found := strings.Cut(value, ":")
		if !found || key == "" {
			return nil, fmt.Errorf("invalid %s entry %d; expected key:value", option, i+1)
		}
		result.Append(key, strings.TrimSpace(content))
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("--mlmd-header-file must contain at least one key:value line")
	}
	return result, nil
}

func readCredentialFile(option, path string) (string, error) {
	// Reject special files before opening and allow the symlinks used by
	// projected Kubernetes Secret volumes.
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("cannot access %s; check the file path and permissions", option)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s must refer to a regular file", option)
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("cannot open %s; check the file path and permissions", option)
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s must refer to a regular file", option)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s must have owner-only permissions; use 0400 or 0600", option)
	}
	const maxCredentialBytes = 64 << 10
	content, err := io.ReadAll(io.LimitReader(file, maxCredentialBytes+1))
	if err != nil {
		return "", fmt.Errorf("cannot read %s; check file access", option)
	}
	if len(content) > maxCredentialBytes {
		return "", fmt.Errorf("%s must be at most %d bytes", option, maxCredentialBytes)
	}
	return string(content), nil
}
