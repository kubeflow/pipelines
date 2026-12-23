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
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/kubeflow/pipelines/backend/src/apiserver/migration/mlmd"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	pb "github.com/kubeflow/pipelines/third_party/ml-metadata/go/ml_metadata"
	"google.golang.org/grpc/metadata"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

type headers []string

func (values *headers) String() string         { return strings.Join(*values, ",") }
func (values *headers) Set(value string) error { *values = append(*values, value); return nil }

func validateCandidate(input io.Reader) error {
	decoder := yaml.NewYAMLOrJSONDecoder(input, 4096)
	var deployment appsv1.Deployment
	if err := decoder.Decode(&deployment); err != nil {
		return fmt.Errorf("read candidate API Deployment from stdin: %w", err)
	}
	if deployment.APIVersion != appsv1.SchemeGroupVersion.String() || deployment.Kind != "Deployment" {
		return fmt.Errorf("expected an apps/v1 Deployment on stdin")
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("expected exactly one candidate API Deployment on stdin")
	}
	return mlmd.ValidateCutoverImage(&deployment)
}

func run() error {
	args := os.Args[1:]
	if len(args) != 0 && args[0] == "validate-candidate" {
		if len(args) != 1 {
			return fmt.Errorf("usage: mlmd-migrate validate-candidate < candidate-deployment.yaml")
		}
		return validateCandidate(os.Stdin)
	}
	var address, dsn, dsnFile, headerFile, namespace, deployment, recurringDeployment string
	var useTLS, drainCheck, gateOnly, capacityOnly, waitForPods, sourceSingleUser, sourceOnly, scheduleInventory bool
	options := mlmd.MigrationOptions{DestinationModeUnspecified: true}
	var extraHeaders headers
	if len(args) == 1 && args[0] == "--check-release-eligibility" {
		if !mlmd.CutoverEnabled {
			return errors.New(mlmd.CutoverHoldMessage)
		}
		return nil
	}
	validate := len(args) != 0 && args[0] == "validate"
	cutoverCapacity := len(args) != 0 && args[0] == "check-cutover-capacity"
	if validate || cutoverCapacity {
		args = args[1:]
	}
	const usage = "mlmd-migrate [validate|validate-candidate|check-cutover-capacity]"
	flags := flag.NewFlagSet(usage, flag.ContinueOnError)
	flags.SetOutput(flag.CommandLine.Output())
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: "+usage+" [options]")
		if !mlmd.CutoverEnabled {
			fmt.Fprintln(flags.Output(), mlmd.CutoverHoldMessage)
		}
		fmt.Fprintln(flags.Output(), "Use a planned maintenance window and back up the KFP database before migration.")
		fmt.Fprintln(flags.Output(), "For migration, supply both disk measurements or verify capacity independently and pass --skip-capacity-check.")
		flags.PrintDefaults()
	}
	flags.StringVar(&address, "mlmd-address", os.Getenv("KFP_MLMD_ADDRESS"), "MLMD gRPC host:port")
	flags.StringVar(&dsn, "mysql-dsn", "", "MySQL driver DSN for the KFP database (remote TCP requires tls=true; use --mysql-dsn-file for credentials)")
	flags.StringVar(&namespace, "namespace", "kubeflow", "namespace of the API Deployment")
	flags.StringVar(&deployment, "deployment", "ml-pipeline", "API Deployment to fence")
	flags.StringVar(&recurringDeployment, "recurring-deployment", "", "expected recurring-run Deployment (defaults to the recorded Deployment)")
	flags.BoolVar(&sourceSingleUser, "source-single-user", false, "allow verified stored Workflow ownership for a legacy single-user source")
	flags.BoolVar(&useTLS, "mlmd-tls", false, "use TLS for the MLMD connection")
	flags.BoolVar(&sourceOnly, "source-only", false, "validate the source and supplied capacity independently of active runs")
	flags.BoolVar(&scheduleInventory, "schedule-inventory", false, "compare recurring jobs with ScheduledWorkflows for a dedicated installation")
	flags.BoolVar(&drainCheck, "drain-check", false, "verify terminal KFP runs and Workflow reports before fencing old replicas")
	flags.BoolVar(&gateOnly, "gate-only", false, "verify the full writer fence without migrating")
	flags.BoolVar(&waitForPods, "wait-for-deployment-pods", false, "wait for the scaled-down --deployment's pods to terminate")
	flags.Var(&extraHeaders, "mlmd-header", "gRPC header as key:value (repeatable; requires --mlmd-tls; use --mlmd-header-file for credentials)")
	flags.StringVar(&dsnFile, "mysql-dsn-file", "", "owner-only file (0400 or 0600) containing the MySQL DSN")
	flags.StringVar(&headerFile, "mlmd-header-file", "", "owner-only file (0400 or 0600) with one gRPC header per line (requires --mlmd-tls)")
	flags.BoolVar(&options.MultiUser, "multi-user", false, "destination deployment mode (set true or false explicitly for migration)")
	flags.Uint64Var(&options.DiskBudget.AvailableBytes, "available-disk-bytes", 0, "free bytes on the destination MySQL data volume")
	flags.Uint64Var(&options.DiskBudget.MLMDDatabaseBytes, "mlmd-database-bytes", 0, "allocated bytes of the source MLMD database")
	flags.Uint64Var(&options.DiskBudget.MeasuredLegacyTasksBytes, "legacy-tasks-bytes", 0, "measured bytes of the legacy MariaDB tasks table when its allocation cannot be read separately")
	flags.BoolVar(&options.SkipCapacityCheck, "skip-capacity-check", false, "skip the migration disk capacity check after verifying capacity independently")
	flags.BoolVar(&capacityOnly, "check-capacity", false, "report the read-only destination disk capacity check")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	var capacityMeasurementsProvided bool
	flags.Visit(func(option *flag.Flag) {
		switch option.Name {
		case "multi-user":
			options.DestinationModeUnspecified = false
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
	}
	if cutoverCapacity && !options.SkipCapacityCheck && !capacityMeasurementsProvided {
		return fmt.Errorf("supply positive values for both --available-disk-bytes and --mlmd-database-bytes, or verify capacity independently and pass --skip-capacity-check")
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if sourceOnly && !validate {
		return fmt.Errorf("--source-only requires validate")
	}
	if scheduleInventory && (validate || drainCheck || gateOnly || capacityOnly || waitForPods) {
		return fmt.Errorf("choose one migration check mode")
	}
	if cutoverCapacity && (drainCheck || gateOnly || capacityOnly || waitForPods || scheduleInventory) {
		return fmt.Errorf("check-cutover-capacity cannot be combined with another check mode")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if waitForPods {
		if validate || drainCheck || gateOnly || capacityOnly {
			return fmt.Errorf("choose at most one check mode")
		}
		kubeConfig, err := util.GetKubernetesConfig()
		if err != nil {
			return fmt.Errorf("load Kubernetes config for Deployment wait: %w", err)
		}
		kubeConfig.Timeout = 30 * time.Second
		kube, err := kubernetes.NewForConfig(kubeConfig)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
		defer cancel()
		return mlmd.WaitForDeploymentPods(ctx, kube, namespace, deployment)
	}
	if validate && (drainCheck || gateOnly || capacityOnly) {
		return fmt.Errorf("validate cannot be combined with a check mode")
	}
	if !mlmd.CutoverEnabled && !validate && !cutoverCapacity && !capacityOnly && !drainCheck && !gateOnly && !scheduleInventory {
		return errors.New(mlmd.CutoverHoldMessage)
	}
	if dsn == "" && dsnFile == "" {
		dsn = os.Getenv("KFP_MLMD_MYSQL_DSN")
	}
	if dsn == "" && dsnFile == "" {
		return fmt.Errorf("--mysql-dsn or KFP_MLMD_MYSQL_DSN is required")
	}
	if (drainCheck && gateOnly) || (capacityOnly && (drainCheck || gateOnly)) {
		return fmt.Errorf("choose at most one check mode")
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
	database := sql.OpenDB(connector)
	defer database.Close()
	if sourceOnly {
		checkCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		return validateSourceOnly(checkCtx, database, address, useTLS, metadataValues, options.DiskBudget)
	}
	if cutoverCapacity && options.SkipCapacityCheck {
		return json.NewEncoder(os.Stdout).Encode(map[string]bool{"disk_capacity_skipped": true})
	}
	if capacityOnly || cutoverCapacity {
		if cutoverCapacity {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Minute)
			defer cancel()
		}
		report, err := mlmd.CheckDiskCapacity(ctx, database, options.DiskBudget)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(report)
	}

	var gate mlmd.DrainGate
	var state mlmd.StartupState
	if !drainCheck && !gateOnly && !validate && !scheduleInventory {
		state, err = mlmd.ClassifyStartup(ctx, database, "mysql")
		if err != nil {
			return err
		}
		if state == mlmd.MigrationRequired && address == "" {
			return fmt.Errorf("incomplete MLMD migration requires --mlmd-address")
		}
	}
	checkFence := state == mlmd.MigrationRequired || state == mlmd.CleanupPending
	if checkFence || drainCheck || gateOnly || validate || scheduleInventory {
		kubeConfig, err := util.GetKubernetesConfig()
		if err != nil {
			return fmt.Errorf("load Kubernetes config for writer fence: %w", err)
		}
		kubeConfig.Timeout = 30 * time.Second
		workflowClient, err := dynamic.NewForConfig(kubeConfig)
		if err != nil {
			return err
		}
		gate = mlmd.DrainGate{Database: database, Workflows: workflowClient, Namespace: namespace, Deployment: deployment, RecurringDeployment: recurringDeployment, SourceSingleUser: sourceSingleUser}
		if checkFence || gateOnly || sourceSingleUser {
			gate.Kubernetes, err = kubernetes.NewForConfig(kubeConfig)
			if err != nil {
				return err
			}
		}
		if scheduleInventory {
			checkCtx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			report, err := mlmd.InspectSchedules(checkCtx, database, workflowClient, namespace)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(report)
		}
		if drainCheck {
			checkCtx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			activeRuns, err := gate.CountActiveRuns(checkCtx)
			if err != nil {
				return fmt.Errorf("drain check failed: %w", err)
			}
			var blocked error
			if activeRuns > 0 {
				blocked = fmt.Errorf("drain check blocked: at least one KFP run is not terminal (%d active runs)", activeRuns)
			} else {
				blockers, err := gate.Blockers(checkCtx)
				if err != nil {
					return fmt.Errorf("drain check failed: %w", err)
				}
				if len(blockers) > 0 {
					blocked = fmt.Errorf("drain check blocked: %s", strings.Join(blockers[:min(len(blockers), 10)], "; "))
				}
			}
			status := "drained"
			if blocked != nil {
				status = "blocked"
			}
			outputErr := json.NewEncoder(os.Stdout).Encode(struct {
				Version    int    `json:"version"`
				Status     string `json:"status"`
				ActiveRuns int64  `json:"activeRuns"`
			}{Version: 1, Status: status, ActiveRuns: activeRuns})
			return errors.Join(blocked, outputErr)
		}
		if checkFence || gateOnly {
			if err := gate.Check(ctx); err != nil {
				return fmt.Errorf("migration refused: %w", err)
			}
			if gateOnly {
				return json.NewEncoder(os.Stdout).Encode(map[string]string{"status": "fenced"})
			}
		}
	}

	var source pb.MetadataStoreServiceClient
	if address != "" && (validate || checkFence) {
		connection, err := mlmd.DialSource(address, useTLS)
		if err != nil {
			return err
		}
		defer connection.Close()
		ctx = metadata.NewOutgoingContext(ctx, metadataValues)
		source = pb.NewMetadataStoreServiceClient(connection)
	}
	if validate {
		validationCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		sourceErr := mlmd.ValidateSource(validationCtx, database, source)
		blockers, drainErr := gate.Blockers(validationCtx)
		status := "validated"
		if sourceErr != nil || drainErr != nil || len(blockers) != 0 {
			status = "blocked"
		}
		outputErr := json.NewEncoder(os.Stdout).Encode(struct {
			Status   string   `json:"status"`
			Blockers []string `json:"blockers,omitempty"`
		}{status, blockers})
		if len(blockers) != 0 {
			drainErr = errors.Join(drainErr, fmt.Errorf("%d active runs or Workflow blockers", len(blockers)))
		}
		return errors.Join(sourceErr, drainErr, outputErr)
	}
	report, err := mlmd.MigrateFenced(ctx, source, database, options, gate)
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

func validateSourceOnly(ctx context.Context, database *sql.DB, address string, useTLS bool, headers metadata.MD, budget mlmd.DiskBudget) error {
	state, err := mlmd.ClassifyStartup(ctx, database, "mysql")
	if err != nil {
		return err
	}
	report := struct {
		Version int    `json:"version"`
		Status  string `json:"status"`
		Schema  string `json:"schema"`
	}{Version: 1, Status: "classified"}
	report.Schema = map[mlmd.StartupState]string{
		mlmd.Fresh:             "fresh",
		mlmd.Native:            "native",
		mlmd.MigrationRequired: "migrationRequired",
		mlmd.CleanupPending:    "cleanupPending",
	}[state]
	if report.Schema == "" {
		return fmt.Errorf("unrecognized KFP schema state")
	}
	if address != "" {
		if state != mlmd.MigrationRequired {
			return fmt.Errorf("source database is not in a legacy MLMD migration state")
		}
		connection, err := mlmd.DialSource(address, useTLS)
		if err != nil {
			return err
		}
		defer connection.Close()
		sourceCtx := metadata.NewOutgoingContext(ctx, headers)
		if err := mlmd.ValidateSource(sourceCtx, database, pb.NewMetadataStoreServiceClient(connection)); err != nil {
			return err
		}
		report.Status = "validated"
	}
	if state != mlmd.Native && budget.AvailableBytes > 0 {
		if _, err := mlmd.CheckDiskCapacity(ctx, database, budget); err != nil {
			return err
		}
	}
	return json.NewEncoder(os.Stdout).Encode(report)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
