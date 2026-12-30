// Copyright 2020 The Kubeflow Authors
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

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/golang/glog"
	"github.com/gorilla/mux"
	"github.com/kubeflow/pipelines/backend/src/apiserver/resource"
	"github.com/kubeflow/pipelines/backend/src/common/util"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

const (
	RunKey  = "run_id"
	NodeKey = "node_id"
)

type RunLogServer struct {
	*BaseRunServer
	httpClient *http.Client
	admission  logAdmission
	// read replaces reading the logs of pods and archives, if set.
	read LogReader
}

// LogReader copies the log of a run's node to destination.
type LogReader func(ctx context.Context, runID, nodeID string, follow bool, destination io.Writer) error

// ReadFrom makes the server use reader, for a deployment without pods or
// archives. Access and capacity are checked as before.
func (s *RunLogServer) ReadFrom(reader LogReader) {
	s.read = reader
}

// Log streaming endpoint
// This endpoint is not exposed through grpc endpoint, since grpc-gateway cannot handle native HTTP content streaming.
func (s *RunLogServer) ReadRunLog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	vars := mux.Vars(r)

	runId, ok := vars[RunKey]
	if !ok {
		s.writeErrorToResponse(w, http.StatusBadRequest, fmt.Errorf("missing path parameter: '%s')", RunKey))
		return
	}

	nodeId, ok := vars[NodeKey]
	if !ok {
		s.writeErrorToResponse(w, http.StatusBadRequest, fmt.Errorf("missing path parameter: '%s')", NodeKey))
		return
	}

	follow := r.URL.Query().Get("follow") == "true" // defaults to false

	kind := "finite"
	if r.URL.Query().Get("archive_context") == "true" {
		kind = "context"
	} else if follow {
		kind = "follow"
	}
	if r.Context().Err() != nil {
		return
	}
	reject := func() {
		logRejected.WithLabelValues(kind).Inc()
		w.Header().Set("Retry-After", "2")
		s.writeErrorToResponse(w, http.StatusTooManyRequests, resource.ErrLogCapacity)
	}
	if !s.admission.acquire(kind) {
		reject()
		return
	}
	started := time.Now()
	defer s.admission.release(kind)
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	// Arm interruption only when a stream starts writing. Expiring a socket
	// during an upstream lookup would also prevent a pre-stream 504.
	expired := func() bool {
		if ctx.Err() == nil {
			return false
		}
		if ctx.Err() == context.DeadlineExceeded {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(5 * time.Second))
			s.writeErrorToResponse(w, http.StatusGatewayTimeout, errors.New("log read timed out"))
		}
		return true
	}
	r = r.WithContext(ctx)
	defer func() {
		logDuration.WithLabelValues(kind).Observe(time.Since(started).Seconds())
		if ctx.Err() != nil {
			logCanceled.WithLabelValues(kind).Inc()
		}
	}()
	var releaseCaller func()
	namespace, authErr := s.authorize(r, runId, func(user string) bool {
		var ok bool
		releaseCaller, ok = s.admission.callers.acquire(user, kind, maxActiveLogs/4)
		return ok
	})
	if releaseCaller != nil {
		defer releaseCaller()
	}
	if expired() {
		return
	}
	if errors.Is(authErr, resource.ErrLogCapacity) {
		reject()
		return
	}
	if authErr != nil {
		defer interruptResponseWrites(ctx, w)()
		s.writeLogAccessError(w, authErr, "failed to authorize the request. Check if you have access to namespace logs")
		return
	}

	if namespace != "" {
		release, ok := s.admission.namespaces.acquire(namespace, kind, maxActiveLogs/2)
		if !ok {
			reject()
			return
		}
		defer release()
	}

	read := s.resourceManager.ReadLog
	if s.read != nil {
		read = s.read
	}
	if kind == "context" && s.read != nil {
		w.Header().Set("X-KFP-Log-Source", "unavailable")
		s.writeErrorToResponse(w, http.StatusNotFound, resource.ErrLogSourceUnavailable)
		return
	}
	if kind == "context" {
		identity, err := s.resourceManager.GetRunLogArchiveContext(ctx, runId, nodeId)
		if expired() {
			return
		}
		defer interruptResponseWrites(ctx, w)()
		if errors.Is(err, resource.ErrLogCapacity) {
			reject()
			return
		}
		if err != nil {
			s.writeLogAccessError(w, err, "run log context unavailable")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(identity); err != nil {
			glog.Errorf("Failed to write archive context: %v", err)
		}
		return
	}

	// Set the success headers without committing a status code: the first
	// streamed log write sends 200 implicitly, while a validation failure
	// inside ReadLog can still produce a non-2xx JSON response.
	w.Header().Set("Content-Type", "text/plain")

	dst := &runLogResponseWriter{ResponseWriter: w, follow: follow, started: started, kind: kind, ctx: ctx}
	defer func() {
		if dst.stop != nil {
			dst.stop()
		}
	}()
	err := read(r.Context(), runId, nodeId, follow, dst)
	if dst.stop != nil {
		if ctx.Err() != nil {
			panic(http.ErrAbortHandler)
		}
	} else {
		if expired() {
			return
		}
		defer interruptResponseWrites(ctx, w)()
	}
	if err != nil {
		if dst.written {
			// Abort the HTTP stream so clients never mistake a truncated log for EOF.
			panic(http.ErrAbortHandler)
		}
		switch {
		case errors.Is(err, resource.ErrLogCapacity):
			reject()
		case errors.Is(err, resource.ErrLogSourceUnavailable):
			w.Header().Set("X-KFP-Log-Source", "unavailable")
			s.writeErrorToResponse(w, http.StatusNotFound, err)
		case util.IsUserErrorCodeMatch(err, codes.PermissionDenied), util.IsUserErrorCodeMatch(err, codes.FailedPrecondition):
			writeRunLogError(w, http.StatusForbidden, err, "log access denied for this run")
		default:
			writeRunLogError(w, http.StatusInternalServerError, err, "failed to read run logs")
		}
	}
}

// A canceled context stops upstream reads, but cannot unblock a write to
// a stalled client. Wait for any in-flight callback before returning the
// ResponseWriter to net/http. Normal completion stops the callback first.
func interruptResponseWrites(ctx context.Context, w http.ResponseWriter) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now())
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

// Delay committing headers until a log write so validation errors remain JSON.
// Once streaming starts, flush short writes and never append an error response.
type runLogResponseWriter struct {
	http.ResponseWriter
	ctx     context.Context
	stop    func()
	follow  bool
	written bool
	started time.Time
	kind    string
}

func (w *runLogResponseWriter) Write(data []byte) (int, error) {
	if w.stop == nil {
		if err := w.ctx.Err(); err != nil {
			return 0, err
		}
		w.stop = interruptResponseWrites(w.ctx, w.ResponseWriter)
	}
	n, err := w.ResponseWriter.Write(data)
	if n > 0 {
		if !w.written {
			logFirstByte.WithLabelValues(w.kind).Observe(time.Since(w.started).Seconds())
		}
		logBytes.WithLabelValues(w.kind).Add(float64(n))
		w.written = true
		if w.follow {
			if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	}
	return n, err
}

// This route is registered directly on the mux rather than through grpc-gateway,
// so the caller identity arrives in the request headers, not in gRPC metadata.
// Copy the headers into metadata so the authenticators can read them, as
// canUploadVersionedPipeline does.
// The dedicated readLog verb keeps log access behind a SubjectAccessReview even
// in shared read mode, which auto-approves the shared get/list verbs.
func (s *RunLogServer) authorize(r *http.Request, runID string, admit func(string) bool) (string, error) {
	md := metadata.MD{}
	for key, values := range r.Header {
		md.Set(key, values...)
	}
	ctx := metadata.NewIncomingContext(r.Context(), md)
	return s.resourceManager.AuthorizeRunLog(ctx, runID, admit)
}

// Missing scope and authorization denials return 403. A missing run never
// reaches SubjectAccessReview, so an authorizer outage can produce a 5xx
// only for a run that reached that check. Keep diagnostic details server-side.
func (s *RunLogServer) writeLogAccessError(w http.ResponseWriter, err error, denied string) {
	switch {
	case util.IsUserErrorCodeMatch(err, codes.Unauthenticated):
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeRunLogError(w, http.StatusUnauthorized, err, "authentication required. Sign in and retry")
	case util.IsUserErrorCodeMatch(err, codes.Internal):
		writeRunLogError(w, http.StatusInternalServerError, err, "failed to resolve run log access. Retry later")
	case util.IsUserErrorCodeMatch(err, codes.Unavailable):
		writeRunLogError(w, http.StatusServiceUnavailable, err, "run log access checks are unavailable. Retry later")
	default:
		writeRunLogError(w, http.StatusForbidden, err, denied)
	}
}

func (s *RunLogServer) writeErrorToResponse(w http.ResponseWriter, code int, err error) {
	writeRunLogError(w, code, err, err.Error())
}

func writeRunLogError(w http.ResponseWriter, code int, cause error, publicMessage string) {
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden:
		// The cause may include caller identity, namespace or resource names.
		// Keep routine diagnostics anonymous. These logs are not an audit trail.
		var userErr *util.UserError
		if errors.As(cause, &userErr) {
			glog.Infof("Run log denied: %s", userErr.ExternalStatusCode())
		} else {
			glog.Errorf("Failed to read run log. Error: %v", cause)
		}
	case http.StatusTooManyRequests:
		// Already counted by the log rejection metric.
	default:
		glog.Errorf("Failed to read run log. Error: %v", cause)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	errorResponse := &apiError{ErrorMessage: publicMessage}
	errBytes, err := json.Marshal(errorResponse)
	if err != nil {
		w.Write([]byte("Error reading run log"))
	}
	w.Write(errBytes)
}

func NewRunLogServer(resourceManager *resource.ResourceManager) *RunLogServer {
	return &RunLogServer{
		admission: logAdmission{maxActive: maxActiveLogs, maxFollows: maxFollowingLogs},
		BaseRunServer: &BaseRunServer{
			resourceManager: resourceManager,
			options:         &RunServerOptions{CollectMetrics: false},
		},
		httpClient: http.DefaultClient,
	}
}
