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

package archive

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/kubeflow/pipelines/backend/src/common/util"
)

type LogFormat string

const (
	LogFormatJSON = LogFormat("json-lines")
	LogFormatText = LogFormat("text")

	maxArchivedLogLineBytes = 1 << 20 // 1 MiB
)

type ExtractLogOptions struct {
	LogFormat  LogFormat
	Timestamps bool
}

type LogArchiveInterface interface {
	GetLogObjectKey(workflow util.ExecutionSpec, nodeId string) (string, error)
	CopyLogFromArchive(logContent []byte, dst io.Writer, opts ExtractLogOptions) error
	CopyLogFromArchiveReader(logReader io.Reader, dst io.Writer, opts ExtractLogOptions) error
}

// Log Archive.
type RunLogEntry struct {
	Log       string    `json:"log"`
	Timestamp time.Time `json:"timestamp,omitempty"`
}

// Inspired on fluent-bit parsers
// https://github.com/fluent/fluent-bit/blob/master/tests/runtime/data/kubernetes/parsers.conf
//
//	                              Apache License
//	                        Version 2.0, January 2004
//	                     http://www.apache.org/licenses/
//
//	TERMS AND CONDITIONS FOR USE, REPRODUCTION, AND DISTRIBUTION
//
//	1. Definitions.
//
//	   "License" shall mean the terms and conditions for use, reproduction,
//	   and distribution as defined by Sections 1 through 9 of this document.
//
//	   "Licensor" shall mean the copyright owner or entity authorized by
//	   the copyright owner that is granting the License.
//
//	   "Legal Entity" shall mean the union of the acting entity and all
//	   other entities that control, are controlled by, or are under common
//	   control with that entity. For the purposes of this definition,
//	   "control" means (i) the power, direct or indirect, to cause the
//	   direction or management of such entity, whether by contract or
//	   otherwise, or (ii) ownership of fifty percent (50%) or more of the
//	   outstanding shares, or (iii) beneficial ownership of such entity.
//
//	   "You" (or "Your") shall mean an individual or Legal Entity
//	   exercising permissions granted by this License.
//
//	   "Source" form shall mean the preferred form for making modifications,
//	   including but not limited to software source code, documentation
//	   source, and configuration files.
//
//	   "Object" form shall mean any form resulting from mechanical
//	   transformation or translation of a Source form, including but
//	   not limited to compiled object code, generated documentation,
//	   and conversions to other media types.
//
//	   "Work" shall mean the work of authorship, whether in Source or
//	   Object form, made available under the License, as indicated by a
//	   copyright notice that is included in or attached to the work
//	   (an example is provided in the Appendix below).
//
//	   "Derivative Works" shall mean any work, whether in Source or Object
//	   form, that is based on (or derived from) the Work and for which the
//	   editorial revisions, annotations, elaborations, or other modifications
//	   represent, as a whole, an original work of authorship. For the purposes
//	   of this License, Derivative Works shall not include works that remain
//	   separable from, or merely link (or bind by name) to the interfaces of,
//	   the Work and Derivative Works thereof.
//
//	   "Contribution" shall mean any work of authorship, including
//	   the original version of the Work and any modifications or additions
//	   to that Work or Derivative Works thereof, that is intentionally
//	   submitted to Licensor for inclusion in the Work by the copyright owner
//	   or by an individual or Legal Entity authorized to submit on behalf of
//	   the copyright owner. For the purposes of this definition, "submitted"
//	   means any form of electronic, verbal, or written communication sent
//	   to the Licensor or its representatives, including but not limited to
//	   communication on electronic mailing lists, source code control systems,
//	   and issue tracking systems that are managed by, or on behalf of, the
//	   Licensor for the purpose of discussing and improving the Work, but
//	   excluding communication that is conspicuously marked or otherwise
//	   designated in writing by the copyright owner as "Not a Contribution."
//
//	   "Contributor" shall mean Licensor and any individual or Legal Entity
//	   on behalf of whom a Contribution has been received by Licensor and
//	   subsequently incorporated within the Work.
//
//	2. Grant of Copyright License. Subject to the terms and conditions of
//	   this License, each Contributor hereby grants to You a perpetual,
//	   worldwide, non-exclusive, no-charge, royalty-free, irrevocable
//	   copyright license to reproduce, prepare Derivative Works of,
//	   publicly display, publicly perform, sublicense, and distribute the
//	   Work and such Derivative Works in Source or Object form.
//
//	3. Grant of Patent License. Subject to the terms and conditions of
//	   this License, each Contributor hereby grants to You a perpetual,
//	   worldwide, non-exclusive, no-charge, royalty-free, irrevocable
//	   (except as stated in this section) patent license to make, have made,
//	   use, offer to sell, sell, import, and otherwise transfer the Work,
//	   where such license applies only to those patent claims licensable
//	   by such Contributor that are necessarily infringed by their
//	   Contribution(s) alone or by combination of their Contribution(s)
//	   with the Work to which such Contribution(s) was submitted. If You
//	   institute patent litigation against any entity (including a
//	   cross-claim or counterclaim in a lawsuit) alleging that the Work
//	   or a Contribution incorporated within the Work constitutes direct
//	   or contributory patent infringement, then any patent licenses
//	   granted to You under this License for that Work shall terminate
//	   as of the date such litigation is filed.
//
//	4. Redistribution. You may reproduce and distribute copies of the
//	   Work or Derivative Works thereof in any medium, with or without
//	   modifications, and in Source or Object form, provided that You
//	   meet the following conditions:
//
//	   (a) You must give any other recipients of the Work or
//	       Derivative Works a copy of this License; and
//
//	   (b) You must cause any modified files to carry prominent notices
//	       stating that You changed the files; and
//
//	   (c) You must retain, in the Source form of any Derivative Works
//	       that You distribute, all copyright, patent, trademark, and
//	       attribution notices from the Source form of the Work,
//	       excluding those notices that do not pertain to any part of
//	       the Derivative Works; and
//
//	   (d) If the Work includes a "NOTICE" text file as part of its
//	       distribution, then any Derivative Works that You distribute must
//	       include a readable copy of the attribution notices contained
//	       within such NOTICE file, excluding those notices that do not
//	       pertain to any part of the Derivative Works, in at least one
//	       of the following places: within a NOTICE text file distributed
//	       as part of the Derivative Works; within the Source form or
//	       documentation, if provided along with the Derivative Works; or,
//	       within a display generated by the Derivative Works, if and
//	       wherever such third-party notices normally appear. The contents
//	       of the NOTICE file are for informational purposes only and
//	       do not modify the License. You may add Your own attribution
//	       notices within Derivative Works that You distribute, alongside
//	       or as an addendum to the NOTICE text from the Work, provided
//	       that such additional attribution notices cannot be construed
//	       as modifying the License.
//
//	   You may add Your own copyright statement to Your modifications and
//	   may provide additional or different license terms and conditions
//	   for use, reproduction, or distribution of Your modifications, or
//	   for any such Derivative Works as a whole, provided Your use,
//	   reproduction, and distribution of the Work otherwise complies with
//	   the conditions stated in this License.
//
//	5. Submission of Contributions. Unless You explicitly state otherwise,
//	   any Contribution intentionally submitted for inclusion in the Work
//	   by You to the Licensor shall be under the terms and conditions of
//	   this License, without any additional terms or conditions.
//	   Notwithstanding the above, nothing herein shall supersede or modify
//	   the terms of any separate license agreement you may have executed
//	   with Licensor regarding such Contributions.
//
//	6. Trademarks. This License does not grant permission to use the trade
//	   names, trademarks, service marks, or product names of the Licensor,
//	   except as required for reasonable and customary use in describing the
//	   origin of the Work and reproducing the content of the NOTICE file.
//
//	7. Disclaimer of Warranty. Unless required by applicable law or
//	   agreed to in writing, Licensor provides the Work (and each
//	   Contributor provides its Contributions) on an "AS IS" BASIS,
//	   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or
//	   implied, including, without limitation, any warranties or conditions
//	   of TITLE, NON-INFRINGEMENT, MERCHANTABILITY, or FITNESS FOR A
//	   PARTICULAR PURPOSE. You are solely responsible for determining the
//	   appropriateness of using or redistributing the Work and assume any
//	   risks associated with Your exercise of permissions under this License.
//
//	8. Limitation of Liability. In no event and under no legal theory,
//	   whether in tort (including negligence), contract, or otherwise,
//	   unless required by applicable law (such as deliberate and grossly
//	   negligent acts) or agreed to in writing, shall any Contributor be
//	   liable to You for damages, including any direct, indirect, special,
//	   incidental, or consequential damages of any character arising as a
//	   result of this License or out of the use or inability to use the
//	   Work (including but not limited to damages for loss of goodwill,
//	   work stoppage, computer failure or malfunction, or any and all
//	   other commercial damages or losses), even if such Contributor
//	   has been advised of the possibility of such damages.
//
//	9. Accepting Warranty or Additional Liability. While redistributing
//	   the Work or Derivative Works thereof, You may choose to offer,
//	   and charge a fee for, acceptance of support, warranty, indemnity,
//	   or other liability obligations and/or rights consistent with this
//	   License. However, in accepting such obligations, You may act only
//	   on Your own behalf and on Your sole responsibility, not on behalf
//	   of any other Contributor, and only if You agree to indemnify,
//	   defend, and hold each Contributor harmless for any liability
//	   incurred by, or claims asserted against, such Contributor by reason
//	   of your accepting any such warranty or additional liability.
//
//	END OF TERMS AND CONDITIONS
var (
	k8sLogPrefixExp  = regexp.MustCompile(`(?m)^(\d{4}-\d{2}-\d{2}T\S+)\s(.+)$`)
	crioLogPrefixExp = regexp.MustCompile(`(?m)^(.+)\s(stdout|stderr)\s\w\s(.+)$`)
)

type LogArchive struct {
	logFileName   string
	logPathPrefix string
}

const archivedLogArtifactName = "main-logs"

func NewLogArchive(logPathPrefix, logFileName string) *LogArchive {
	return &LogArchive{
		logFileName:   logFileName,
		logPathPrefix: logPathPrefix,
	}
}

func (a *LogArchive) GetLogObjectKey(workflow util.ExecutionSpec, nodeID string) (string, error) {
	if a.logPathPrefix == "" || a.logFileName == "" || workflow == nil {
		return "", util.Wrapf(errors.New("invalid log archive configuration"), "configuration: %v", a)
	}
	if archivedLogKey := workflow.ExecutionStatus().FindObjectStoreArtifactKeyOrEmpty(nodeID, archivedLogArtifactName); archivedLogKey != "" {
		return archivedLogKey, nil
	}
	return strings.Join([]string{a.logPathPrefix, workflow.ExecutionName(), nodeID, a.logFileName}, "/"), nil
}

// CopyLogFromArchive copies a task run archived log into expected format.
func (a *LogArchive) CopyLogFromArchive(logContent []byte, dst io.Writer, opts ExtractLogOptions) error {
	return a.CopyLogFromArchiveReader(bytes.NewReader(logContent), dst, opts)
}

// CopyLogFromArchiveReader copies a task run archived log stream into expected format.
func (a *LogArchive) CopyLogFromArchiveReader(logReader io.Reader, dst io.Writer, opts ExtractLogOptions) error {
	reader, closeReader, err := decompressLogArchiveReader(logReader)
	if err != nil {
		return err
	}
	if closeReader != nil {
		defer closeReader()
	}

	// Send the first record promptly, then batch small writes to the response.
	out := bufio.NewWriterSize(dst, 32<<10)
	first := true
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, bufio.MaxScanTokenSize), maxArchivedLogLineBytes)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		if err := writeArchiveRecord(out, line, opts); err != nil {
			return util.NewInternalServerError(err, "error in parsing the log lines")
		}
		if first {
			first = false
			if err := out.Flush(); err != nil {
				return util.NewInternalServerError(err, "error flushing archived log")
			}
		}
	}
	// Deliver processed records even on a read failure. Preserve the source
	// error if flushing the buffered tail also fails.
	flushErr := out.Flush()
	if err := scanner.Err(); err != nil {
		return util.NewInternalServerError(err, "error in scanning the log lines")
	}
	if flushErr != nil {
		return util.NewInternalServerError(flushErr, "error flushing archived log")
	}
	return nil
}

// splitTextRecord recognizes unambiguous text without decoding JSON or
// running the prefix regexps over the entire message. A nil message asks
// the caller to use the full parser.
func splitTextRecord(line []byte) (message, timestamp []byte) {
	if bytes.HasPrefix(bytes.TrimLeft(line, " \t\r\n"), []byte("{")) {
		return nil, nil
	}
	message = line
	if len(line) > 10 && line[4] == '-' && line[7] == '-' && line[10] == 'T' {
		// Match the same date shape as k8sLogPrefixExp. Leave unusual
		// whitespace and malformed dates to the original expressions.
		for _, i := range [...]int{0, 1, 2, 3, 5, 6, 8, 9} {
			if line[i] < '0' || line[i] > '9' {
				return nil, nil
			}
		}
		timestamp, message, _ = bytes.Cut(line, []byte(" "))
		if len(timestamp) < 12 || bytes.ContainsAny(timestamp, "\t\r\f\n") {
			return nil, nil
		}
		for _, prefix := range []string{"stdout F ", "stdout P ", "stderr F ", "stderr P "} {
			if rest, ok := bytes.CutPrefix(message, []byte(prefix)); ok {
				message = rest
				break
			}
		}
	}
	// CRI's greedy prefix selects the last matching marker. JSON strings
	// and arrays can also contain markers that must remain literal.
	if len(message) == 0 || bytes.Contains(message, []byte("stdout")) || bytes.Contains(message, []byte("stderr")) {
		return nil, nil
	}
	return message, timestamp
}

func writeArchiveRecord(dst io.Writer, line []byte, opts ExtractLogOptions) error {
	if message, timestamp := splitTextRecord(line); message != nil {
		return writeLogLn(dst, message, timestamp, opts)
	}
	// Decode a Docker wrapper once. A valid JSON record can still fail
	// decoding into this struct (for example, a numeric log field).
	var entry struct {
		Log       *string   `json:"log"`
		Timestamp time.Time `json:"timestamp,omitempty"`
	}
	decodeErr := json.Unmarshal(line, &entry)
	if decodeErr == nil && entry.Log != nil {
		if opts.LogFormat == LogFormatJSON {
			return writeBytesLn(dst, line)
		}
		if opts.Timestamps && !entry.Timestamp.IsZero() {
			_, err := fmt.Fprintf(dst, "%s %s\n", entry.Timestamp.Format(time.RFC3339), *entry.Log)
			return err
		}
		_, err := fmt.Fprintln(dst, *entry.Log)
		return err
	}
	if decodeErr == nil || json.Valid(line) {
		return writeLogLn(dst, line, nil, opts)
	}
	if result := crioLogPrefixExp.FindSubmatch(line); len(result) == 4 {
		return writeLogLn(dst, result[3], result[1], opts)
	}
	if result := k8sLogPrefixExp.FindSubmatch(line); len(result) == 3 {
		return writeLogLn(dst, result[2], result[1], opts)
	}
	return writeLogLn(dst, line, nil, opts)
}

func decompressLogArchiveReader(logReader io.Reader) (io.Reader, func() error, error) {
	bufferedLogReader := bufio.NewReader(logReader)
	header, err := bufferedLogReader.Peek(2)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return bufferedLogReader, nil, nil
		}
		return nil, nil, err
	}
	// Every gzip-compressed stream starts with the two bytes 0x1f 0x8b.
	if header[0] != 0x1f || header[1] != 0x8b {
		return bufferedLogReader, nil, nil
	}

	decompressedLogs, err := gzip.NewReader(bufferedLogReader)
	if err != nil {
		return nil, nil, err
	}

	bufferedDecompressedLogs := bufio.NewReader(decompressedLogs)
	tarHeader, err := bufferedDecompressedLogs.Peek(512)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return bufferedDecompressedLogs, decompressedLogs.Close, nil
		}
		decompressedLogs.Close()
		return nil, nil, err
	}

	headerReader := tar.NewReader(bytes.NewReader(tarHeader))
	headerInfo, err := headerReader.Next()
	if err != nil || headerInfo.Typeflag != tar.TypeReg {
		return bufferedDecompressedLogs, decompressedLogs.Close, nil
	}

	archiveReader := tar.NewReader(bufferedDecompressedLogs)
	if _, err := archiveReader.Next(); err != nil {
		decompressedLogs.Close()
		return nil, nil, err
	}
	return archiveReader, decompressedLogs.Close, nil
}

func writeLogLn(dst io.Writer, log []byte, timestamp []byte, opts ExtractLogOptions) error {
	if opts.LogFormat == LogFormatJSON {
		var ts time.Time
		if timestamp != nil {
			ts, _ = time.Parse(time.RFC3339, string(timestamp))
		}
		entry := RunLogEntry{Timestamp: ts, Log: string(log)}
		if m, err := json.Marshal(entry); err == nil {
			return writeBytesLn(dst, m)
		}
	} else if opts.Timestamps && timestamp != nil {
		return writeBytesLn(dst, timestamp, []byte{' '}, log)
	}
	return writeBytesLn(dst, log)
}

func writeBytesLn(dst io.Writer, bs ...[]byte) error {
	for _, b := range bs {
		_, err := dst.Write(b)
		if err != nil {
			return err
		}
	}
	_, err := dst.Write([]byte{'\n'})
	return err
}
