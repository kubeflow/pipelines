// Copyright 2024 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package objectstore contains helper methods for using object stores.
package objectstore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
)

// fileScheme is the only accepted form of a file root: an absolute path with
// an empty host.
const fileScheme = "file:///"

// uriReservedCharacters would make a file root's path differ between this
// package, which reads it literally, and helpers that parse it as a URL.
const uriReservedCharacters = "%#"

// localRoot holds the directory under which file roots are accepted. It is
// nil unless the process opted in with SetLocalRoot.
var localRoot atomic.Pointer[string]

// SetLocalRoot permits file:// roots inside directory for this process and
// returns the cleaned directory. An empty directory disables them again.
//
// File roots are disabled by default because pipeline roots are supplied by
// users: a process that serves several users, such as the driver, would
// otherwise write to any path its own filesystem permissions allow.
func SetLocalRoot(directory string) (string, error) {
	if directory == "" {
		localRoot.Store(nil)
		return "", nil
	}
	if !filepath.IsAbs(directory) {
		return "", fmt.Errorf("local artifact root %q is not an absolute path; specify an absolute directory", directory)
	}
	if strings.ContainsAny(directory, uriReservedCharacters+"?") {
		return "", fmt.Errorf("local artifact root %q contains one of the characters %q, which a file:// URI cannot carry unescaped; choose a directory without them", directory, uriReservedCharacters+"?")
	}
	cleaned := filepath.Clean(directory)
	localRoot.Store(&cleaned)
	return cleaned, nil
}

// LocalRootEnabled reports whether this process accepts file:// roots, as
// SetLocalRoot made it.
func LocalRootEnabled() bool {
	return localRoot.Load() != nil
}

// DefaultEndpointInMultiUserMode uses Kubernetes service DNS name with namespace:
// https://kubernetes.io/docs/concepts/services-networking/service/#dns
const DefaultEndpointInMultiUserMode = "seaweedfs.kubeflow:9000"

// S3 session param keys shared by object store config parsing.
//
// If S3 session fields are added or renamed in the launcher/provider config
// flow, update these constants and review the S3-related helpers in this file,
// including StructuredS3Params and HasStructuredS3Settings.
const (
	S3ParamFromEnv        = "fromEnv"
	S3ParamSecretName     = "secretName"
	S3ParamAccessKeyKey   = "accessKeyKey"
	S3ParamSecretKeyKey   = "secretKeyKey"
	S3ParamRegion         = "region"
	S3ParamEndpoint       = "endpoint"
	S3ParamDisableSSL     = "disableSSL"
	S3ParamForcePathStyle = "forcePathStyle"
	S3ParamMaxRetries     = "maxRetries"
)

type Config struct {
	Scheme      string
	BucketName  string
	Prefix      string
	QueryString string
}

type SessionInfo struct {
	Provider string
	Params   map[string]string
}

type GCSParams struct {
	FromEnv    bool
	SecretName string
	TokenKey   string
}

type S3Params struct {
	FromEnv    bool
	SecretName string
	// The k8s secret "Key" for "Artifact SecretKey" and "Artifact AccessKey"
	AccessKeyKey   string
	SecretKeyKey   string
	Region         string
	Endpoint       string
	DisableSSL     bool
	ForcePathStyle bool
	MaxRetries     int
}

func (b *Config) bucketURL() string {
	u := b.Scheme + b.BucketName

	// append prefix=b.prefix to existing queryString
	q := b.QueryString
	if len(b.Prefix) > 0 {
		if len(q) > 0 {
			q = q + "&prefix=" + b.Prefix
		} else {
			q = "?prefix=" + b.Prefix
		}
	}

	u += q
	return u
}

func (b *Config) BucketURL() string {
	return b.bucketURL()
}

// SessionInfoPath preserves the object prefix in the path portion so provider
// lookup can distinguish real bucket query parameters from the synthetic
// ?prefix=... query added for blob.OpenBucket.
func (b *Config) SessionInfoPath() string {
	sessionInfoPath := b.PrefixedBucket()
	if len(b.QueryString) > 0 {
		sessionInfoPath += b.QueryString
	}
	return sessionInfoPath
}

func (b *Config) PrefixedBucket() string {
	return b.Scheme + path.Join(b.BucketName, b.Prefix)
}

// localDirectory returns the directory backing a file root. It rejects roots
// outside the directory enabled with SetLocalRoot.
func (b *Config) localDirectory() (string, error) {
	if b.QueryString != "" {
		return "", fmt.Errorf("file root %q has query parameters, which are not supported; remove them", b.PrefixedBucket()+b.QueryString)
	}
	slashPath := "/" + b.BucketName + "/" + b.Prefix
	if strings.ContainsAny(slashPath, uriReservedCharacters) {
		return "", fmt.Errorf("file root %q contains one of the characters %q, which are not supported; rename the directory", b.PrefixedBucket(), uriReservedCharacters)
	}
	for _, segment := range strings.Split(slashPath, "/") {
		if segment == ".." {
			return "", fmt.Errorf("file root %q contains a parent-directory segment; specify the directory without \"..\"", b.PrefixedBucket())
		}
	}
	directory := filepath.Clean(filepath.FromSlash(slashPath))
	root := localRoot.Load()
	if root == nil {
		return "", fmt.Errorf("file root %q is not supported by this deployment; use an object store root such as s3://bucket/path", b.PrefixedBucket())
	}
	relative, err := filepath.Rel(*root, directory)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("file root %q is outside the local artifact root %q; use a directory inside it", b.PrefixedBucket(), *root)
	}
	return directory, nil
}

// CheckRoot reports why nothing can ever be written under a root: it is not
// a root at all, or it is a file root that this process does not serve. An
// object store that cannot be reached at the moment is no such reason, and
// is not looked at.
func CheckRoot(root string) error {
	_, err := ParseBucketPathToConfig(root)
	return err
}

func (b *Config) Hash() string {
	h := sha256.New()
	fmt.Fprintf(h,
		"%d:%s|%d:%s|%d:%s|%d:%s",
		len(b.Scheme), b.Scheme,
		len(b.BucketName), b.BucketName,
		len(b.Prefix), b.Prefix,
		len(b.QueryString), b.QueryString,
	)
	return hex.EncodeToString(h.Sum(nil))
}

var bucketPattern = regexp.MustCompile(`(^[a-z][a-z0-9]+:///?)([^/?]+)(/[^?]*)?(\?.+)?$`)

func ParseBucketPathToConfig(path string) (*Config, error) {
	parsedPath, err := url.Parse(path)
	if err == nil && hasEscapedQueryDelimiter(parsedPath.EscapedPath()) {
		return nil, fmt.Errorf("parse bucket config failed: encoded query delimiters are not allowed in object paths: %q", path)
	}
	ms := bucketPattern.FindStringSubmatch(path)
	if ms == nil || len(ms) != 5 {
		return nil, fmt.Errorf("parse bucket config failed: unrecognized pipeline root format: %q", path)
	}

	if ms[1] != "gs://" && ms[1] != "s3://" && ms[1] != "minio://" && ms[1] != "mem://" && ms[1] != fileScheme {
		return nil, fmt.Errorf("parse bucket config failed: unsupported Cloud bucket: %q", path)
	}

	prefix := strings.TrimPrefix(ms[3], "/")
	if len(prefix) > 0 && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}

	config := &Config{
		Scheme:      ms[1],
		BucketName:  ms[2],
		Prefix:      prefix,
		QueryString: ms[4],
	}
	if config.Scheme == fileScheme {
		if _, err := config.localDirectory(); err != nil {
			return nil, fmt.Errorf("parse bucket config failed: %w", err)
		}
	}
	return config, nil
}

func IsWithinBucketRoot(rootConfig, candidateConfig *Config) bool {
	if rootConfig == nil || candidateConfig == nil {
		return false
	}
	return rootConfig.Scheme == candidateConfig.Scheme &&
		rootConfig.BucketName == candidateConfig.BucketName &&
		strings.HasPrefix(candidateConfig.Prefix, rootConfig.Prefix)
}

func SplitObjectURI(uri string) (prefix, base string, err error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", "", fmt.Errorf("invalid URI: %w", err)
	}
	if hasEscapedQueryDelimiter(u.EscapedPath()) {
		return "", "", fmt.Errorf("invalid URI: encoded query delimiters are not allowed in object paths")
	}

	// Trim trailing slash (if any)
	cleanPath := strings.TrimSuffix(u.Path, "/")

	// Get base name and dir prefix
	base = path.Base(cleanPath)
	dir := path.Dir(cleanPath)

	// Reconstruct prefix (scheme + host + dir)
	prefix = fmt.Sprintf("%s://%s", u.Scheme, u.Host)
	if dir != "." && dir != "/" {
		prefix += dir
	}
	return prefix, base, nil
}

func hasEscapedQueryDelimiter(escapedPath string) bool {
	lowerPath := strings.ToLower(escapedPath)
	return strings.Contains(lowerPath, "%3f") ||
		strings.Contains(lowerPath, "%26") ||
		strings.Contains(lowerPath, "%23")
}

// ParseProviderFromPath prases the uri and returns the scheme, which is
// used as the Provider string
func ParseProviderFromPath(uri string) (string, error) {
	bucketConfig, err := ParseBucketPathToConfig(uri)
	if err != nil {
		return "", err
	}
	// Cut at the colon: a file root's scheme also carries its path's leading slash.
	provider, _, _ := strings.Cut(bucketConfig.Scheme, ":")
	return provider, nil
}

func StructuredS3Params(p map[string]string) (*S3Params, error) {
	sparams := &S3Params{}
	if val, ok := p[S3ParamFromEnv]; ok {
		boolVal, err := strconv.ParseBool(val)
		if err != nil {
			return nil, err
		}
		sparams.FromEnv = boolVal
	}
	if val, ok := p[S3ParamSecretName]; ok {
		sparams.SecretName = val
	}
	// The k8s secret "Key" for "Artifact SecretKey" and "Artifact AccessKey"
	if val, ok := p[S3ParamAccessKeyKey]; ok {
		sparams.AccessKeyKey = val
	}
	if val, ok := p[S3ParamSecretKeyKey]; ok {
		sparams.SecretKeyKey = val
	}
	if val, ok := p[S3ParamRegion]; ok {
		sparams.Region = val
	}
	if val, ok := p[S3ParamEndpoint]; ok {
		sparams.Endpoint = val
	}
	if val, ok := p[S3ParamDisableSSL]; ok {
		boolVal, err := strconv.ParseBool(val)
		if err != nil {
			return nil, err
		}
		sparams.DisableSSL = boolVal
	}
	if val, ok := p[S3ParamForcePathStyle]; ok {
		boolVal, err := strconv.ParseBool(val)
		if err != nil {
			return nil, err
		}
		sparams.ForcePathStyle = boolVal
	} else {
		sparams.ForcePathStyle = true
	}
	if val, ok := p[S3ParamMaxRetries]; ok {
		intVal, err := strconv.ParseInt(val, 10, 0)
		if err != nil {
			return nil, err
		}
		sparams.MaxRetries = int(intVal)
	}
	return sparams, nil
}

// HasStructuredS3Settings reports whether the session params include explicit
// S3 client settings beyond credential-source metadata.
func HasStructuredS3Settings(p map[string]string) bool {
	for _, key := range []string{
		S3ParamRegion,
		S3ParamEndpoint,
		S3ParamDisableSSL,
		S3ParamForcePathStyle,
		S3ParamMaxRetries,
	} {
		if _, ok := p[key]; ok {
			return true
		}
	}
	return false
}

func StructuredGCSParams(p map[string]string) (*GCSParams, error) {
	sparams := &GCSParams{}
	if val, ok := p["fromEnv"]; ok {
		boolVal, err := strconv.ParseBool(val)
		if err != nil {
			return nil, err
		}
		sparams.FromEnv = boolVal
	}
	if val, ok := p["secretName"]; ok {
		sparams.SecretName = val
	}
	if val, ok := p["tokenKey"]; ok {
		sparams.TokenKey = val
	}
	return sparams, nil
}
