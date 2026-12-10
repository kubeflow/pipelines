// Copyright 2026 The Kubeflow Authors
// SPDX-License-Identifier: Apache-2.0

// The CI probe keeps HTTP and gRPC clients open across the API shutdown.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const legacyListRuns = "/kubeflow.pipelines.backend.api.v2beta1.RunService/ListRuns"

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "Usage: mlmd-service-probe HTTP_URL GRPC_ADDRESS CHECKPOINT_DIR")
		os.Exit(2)
	}
	if err := probe(os.Args[1], os.Args[2], os.Args[3]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func probe(httpURL, grpcAddress, checkpointDir string) error {
	httpClient := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer httpClient.CloseIdleConnections()
	conn, err := grpc.NewClient(grpcAddress, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()

	statusCode, err := httpStatus(httpClient, httpURL)
	if err != nil || statusCode != http.StatusOK {
		return fmt.Errorf("HTTP baseline: status %d, error %v", statusCode, err)
	}
	if err := listRuns(conn); err != nil {
		return fmt.Errorf("gRPC baseline: %w", err)
	}
	if err := os.WriteFile(filepath.Join(checkpointDir, "ready"), nil, 0600); err != nil {
		return err
	}

	deadline := time.Now().Add(10 * time.Minute)
	for {
		if _, err := os.Stat(filepath.Join(checkpointDir, "offline")); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for the offline checkpoint")
		}
		time.Sleep(200 * time.Millisecond)
	}

	statusCode, err = httpStatus(httpClient, httpURL)
	if statusCode != 0 && statusCode != http.StatusServiceUnavailable {
		return fmt.Errorf("HTTP did not report unavailability during migration: status %d, error %v", statusCode, err)
	}
	if err := listRuns(conn); status.Code(err) != codes.Unavailable && status.Code(err) != codes.DeadlineExceeded {
		return fmt.Errorf("gRPC did not report unavailability during migration: %v", err)
	}
	return os.WriteFile(filepath.Join(checkpointDir, "checked"), nil, 0600)
}

func httpStatus(client *http.Client, url string) (int, error) {
	response, err := client.Get(url)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	_, err = io.Copy(io.Discard, response.Body)
	return response.StatusCode, err
}

func listRuns(conn *grpc.ClientConn) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return conn.Invoke(ctx, legacyListRuns, &emptypb.Empty{}, &emptypb.Empty{})
}
