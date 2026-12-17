// Copyright 2025 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package sql provides shared database connection configuration builders
// used by both the apiserver and cache components.
package sql

import (
	"fmt"
	"net/url"
	"strconv"

	"github.com/go-sql-driver/mysql"
	pgx "github.com/jackc/pgx/v5"
)

func CreateMySQLConfig(user, password, mysqlServiceHost, mysqlServicePort,
	dbName, mysqlGroupConcatMaxLen string, mysqlExtraParams map[string]string,
) *mysql.Config {
	params := map[string]string{
		"charset":              "utf8",
		"parseTime":            "True",
		"loc":                  "Local",
		"group_concat_max_len": mysqlGroupConcatMaxLen,
	}

	for k, v := range mysqlExtraParams {
		params[k] = v
	}

	return &mysql.Config{
		User:                 user,
		Passwd:               password,
		Net:                  "tcp",
		Addr:                 fmt.Sprintf("%s:%s", mysqlServiceHost, mysqlServicePort),
		Params:               params,
		DBName:               dbName,
		AllowNativePasswords: true,
	}
}

// ParsePostgreSQLPort reads decimal digits even when the port has leading zeros.
func ParsePostgreSQLPort(value string) (int, error) {
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("invalid PostgreSQL port: %w", err)
	}
	if port == 0 {
		return 0, fmt.Errorf("PostgreSQL port %q must be between 1 and 65535", value)
	}
	return int(port), nil
}

func CreatePostgreSQLConfig(user, password, postgresHost, dbName string, postgresPort int,
	extraParams map[string]string,
) (*pgx.ConnConfig, string, error) {
	if postgresPort < 1 || postgresPort > 65535 {
		return nil, "", fmt.Errorf("PostgreSQL port %d must be between 1 and 65535", postgresPort)
	}
	// Require sslmode to be set explicitly rather than defaulting to a value.
	// Defaulting to "disable" would silently send database traffic without
	// transport encryption on production-facing deployments; failing fast forces
	// operators to make a deliberate choice ("disable" for local development,
	// "verify-full" for production). See backend/README.md.
	if _, ok := extraParams["sslmode"]; !ok {
		return nil, "", fmt.Errorf("sslmode must be explicitly set in PostgreSQL extra params; " +
			"use \"disable\" for local development or \"verify-full\" for production (see backend/README.md)")
	}
	q := url.Values{}
	for k, v := range extraParams {
		q.Set(k, v)
	}
	u := &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, password),
		Host:     fmt.Sprintf("%s:%d", postgresHost, postgresPort),
		Path:     dbName,
		RawQuery: q.Encode(),
	}
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil {
		return nil, "", fmt.Errorf("failed to parse PostgreSQL config: %w", err)
	}
	redactedDSN := fmt.Sprintf("host=%s port=%d user=%s password=*** database=%s sslmode=%s",
		postgresHost, postgresPort, user, dbName, q.Get("sslmode"))
	return cfg, redactedDSN, nil
}
