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
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/go-sql-driver/mysql"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

type headers []string

func (values *headers) String() string         { return strings.Join(*values, ",") }
func (values *headers) Set(value string) error { *values = append(*values, value); return nil }

func run() error {
	var address, dsn, dsnFile, headerFile string
	var useTLS, capacityOnly bool
	options := mlmd.MigrationOptions{DestinationModeUnspecified: true}
	var extraHeaders headers
	flag.StringVar(&address, "mlmd-address", "", "MLMD gRPC host:port")
	flag.StringVar(&dsn, "mysql-dsn", "", "MySQL driver DSN for the KFP database (remote TCP requires tls=true; use --mysql-dsn-file for credentials)")
	flag.StringVar(&dsnFile, "mysql-dsn-file", "", "owner-only file (0400 or 0600) containing the MySQL DSN")
	flag.BoolVar(&useTLS, "mlmd-tls", false, "use TLS for the MLMD connection")
	flag.Var(&extraHeaders, "mlmd-header", "gRPC header as key:value (repeatable; requires --mlmd-tls; use --mlmd-header-file for credentials)")
	flag.StringVar(&headerFile, "mlmd-header-file", "", "owner-only file (0400 or 0600) with one gRPC header per line (requires --mlmd-tls)")
	flag.BoolVar(&options.MultiUser, "multi-user", false, "destination deployment mode (set true or false explicitly for migration)")
	flag.Uint64Var(&options.DiskBudget.AvailableBytes, "available-disk-bytes", 0, "free bytes on the destination MySQL data volume")
	flag.Uint64Var(&options.DiskBudget.MLMDDatabaseBytes, "mlmd-database-bytes", 0, "allocated bytes of the source MLMD database")
	flag.Uint64Var(&options.DiskBudget.MeasuredLegacyTasksBytes, "legacy-tasks-bytes", 0, "measured bytes of the legacy MariaDB tasks table when its allocation cannot be read separately")
	flag.BoolVar(&capacityOnly, "check-capacity", false, "report the read-only destination disk capacity check")
	flag.BoolVar(&options.SkipCapacityCheck, "skip-capacity-check", false, "skip the migration disk capacity check after verifying capacity independently")
	flag.CommandLine.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: mlmd-migrate [options]")
		fmt.Fprintln(flag.CommandLine.Output(), "Expert preview. Use a disposable database for evaluation. Do not use for production migration.")
		fmt.Fprintln(flag.CommandLine.Output(), "For migration, supply both disk measurements or omit both and verify capacity independently.")
		flag.PrintDefaults()
	}
	if err := flag.CommandLine.Parse(os.Args[1:]); err != nil {
		return err
	}
	var capacityMeasurementsProvided, skipCapacitySpecified bool
	flag.CommandLine.Visit(func(option *flag.Flag) {
		switch option.Name {
		case "multi-user":
			options.DestinationModeUnspecified = false
		case "skip-capacity-check":
			skipCapacitySpecified = true
		case "available-disk-bytes", "mlmd-database-bytes", "legacy-tasks-bytes":
			capacityMeasurementsProvided = true
		}
	})
	if capacityOnly || capacityMeasurementsProvided {
		if options.SkipCapacityCheck {
			return fmt.Errorf("--skip-capacity-check cannot be combined with --check-capacity or disk size flags")
		}
		if options.DiskBudget.AvailableBytes == 0 || options.DiskBudget.MLMDDatabaseBytes == 0 {
			return fmt.Errorf("supply positive values for both --available-disk-bytes and --mlmd-database-bytes")
		}
	} else if !skipCapacitySpecified {
		options.SkipCapacityCheck = true
	}
	config, err := mysqlConfig(dsn, dsnFile)
	if err != nil {
		return err
	}
	metadataValues, err := mlmdHeaders(address, useTLS, extraHeaders, headerFile)
	if err != nil {
		return err
	}
	connector, err := mysql.NewConnector(config)
	if err != nil {
		return fmt.Errorf("invalid MySQL connection configuration; check the DSN options")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	database := sql.OpenDB(connector)
	defer database.Close()
	if capacityOnly {
		report, err := mlmd.CheckDiskCapacity(ctx, database, options.DiskBudget)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(report)
	}

	var source pb.MetadataStoreServiceClient
	if address != "" {
		var transport = insecure.NewCredentials()
		if useTLS {
			transport = credentials.NewTLS(nil)
		}
		connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(transport))
		if err != nil {
			return fmt.Errorf("connect to MLMD: %w", err)
		}
		defer connection.Close()
		ctx = metadata.NewOutgoingContext(ctx, metadataValues)
		source = pb.NewMetadataStoreServiceClient(connection)
	}
	report, err := mlmd.Migrate(ctx, source, database, options)
	if err != nil {
		if len(report.Skipped) > 0 || len(report.Warnings) > 0 {
			if encodeErr := json.NewEncoder(os.Stderr).Encode(report); encodeErr != nil {
				return fmt.Errorf("migration incomplete: %w (also failed to write diagnostics: %v)", err, encodeErr)
			}
		}
		return fmt.Errorf("migration incomplete: %w", err)
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		Status string `json:"status"`
		mlmd.Report
	}{Status: "complete", Report: report})
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
