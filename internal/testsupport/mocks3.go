package testsupport

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// S3 fixture constants shared with the worker's environment in tests.
const (
	SourceBucket = "carbon-source-test"
	DashBucket   = "carbon-dash-test"
	SourceID     = "carbon-test-source"
	PlaybackID   = "carbon-test-playback"
)

// ETag returns the quoted hex MD5 of data, as S3 reports it.
func ETag(data []byte) string {
	sum := md5.Sum(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// Download records one GetObject: the key and the If-Match header (nil when
// the request carried none).
type Download struct {
	Key     string
	IfMatch *string
}

// Output is one stored PutObject body with its Content-Type.
type Output struct {
	Data        []byte
	ContentType string
}

// MultipartCall records an operation during a multipart upload.
type MultipartCall struct {
	Action     string
	PartNumber int
	Size       int64
	Token      string
}

type multipartUpload struct {
	key         string
	contentType string
	parts       map[int][]byte
}

// S3Fixture is an in-memory S3 endpoint for Carbon's downloads and uploads.
// All methods are goroutine-safe.
type S3Fixture struct {
	// AllowGet gates successful GET responses: while cleared, a GET blocks
	// for up to 15 s and then fails with 503 SlowDown.
	AllowGet     *Gate
	sourceBucket string
	dashBucket   string

	mu                  sync.Mutex
	changed             chan struct{}
	sources             map[string][]byte
	outputs             map[string]Output
	failGets            int
	failPuts            int
	failPutsTemporarily int
	multipart           map[string]*multipartUpload
	multipartCalls      []MultipartCall
	failParts           map[int]int
	nextUploadID        int
	// throttle, when positive, limits GET bodies to this many bytes per second.
	throttle  int
	downloads []Download
	uploads   []string
	grants    map[string]Grant
}

// Grant is one temporary credential accepted by the fixture, keyed by session token.
type Grant struct {
	AccessKey string
	Bucket    string
	// Object, when set, is the only key the grant may read.
	Object string
	// Prefix, when set, is the key prefix the grant may write.
	Prefix  string
	Expires time.Time
}

// AddGrant registers a temporary credential identified by sessionToken.
func (s *S3Fixture) AddGrant(sessionToken string, grant Grant) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.grants == nil {
		s.grants = map[string]Grant{}
	}
	s.grants[sessionToken] = grant
}

// SetThrottle limits source downloads to bytesPerSecond (0 disables), emulating a slow node link.
func (s *S3Fixture) SetThrottle(bytesPerSecond int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.throttle = bytesPerSecond
}

// SetFailPutCount makes the next n PUTs fail with 403 AccessDenied (an expired presigned or temporary credential).
func (s *S3Fixture) SetFailPutCount(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failPuts = n
}

// SetTemporaryPutFailures makes the next n PutObject requests fail after consuming their bodies.
func (s *S3Fixture) SetTemporaryPutFailures(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failPutsTemporarily = n
}

// SetTemporaryPartFailures makes the next n attempts for partNumber fail after consuming their bodies.
func (s *S3Fixture) SetTemporaryPartFailures(partNumber, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failParts[partNumber] = n
}

// MultipartCalls returns the multipart operations in request order.
func (s *S3Fixture) MultipartCalls() []MultipartCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.multipartCalls)
}

// allowed reports whether r may access bucket/key. Static keys keep their original prefix rules;
// session tokens must match a live grant for the exact object or prefix.
func (s *S3Fixture) allowed(r *http.Request, bucket, key, staticKey string, write bool) bool {
	token := r.Header.Get("X-Amz-Security-Token")
	if token == "" {
		return authenticated(r, staticKey)
	}
	s.mu.Lock()
	grant, ok := s.grants[token]
	s.mu.Unlock()
	if !ok || !authenticated(r, grant.AccessKey) || grant.Bucket != bucket || !time.Now().Before(grant.Expires) {
		return false
	}
	if write {
		return grant.Prefix != "" && strings.HasPrefix(key, grant.Prefix)
	}
	return grant.Object != "" && key == grant.Object
}

// NewS3Fixture returns an empty fixture with AllowGet set.
func NewS3Fixture() *S3Fixture {
	return &S3Fixture{
		AllowGet:     NewGate(true),
		sourceBucket: SourceBucket,
		dashBucket:   DashBucket,
		changed:      make(chan struct{}),
		sources:      map[string][]byte{},
		outputs:      map[string]Output{},
		multipart:    map[string]*multipartUpload{},
		failParts:    map[int]int{},
	}
}

// NewCOSFixture uses a single S3-compatible bucket for both source and DASH objects.
func NewCOSFixture(bucket string) *S3Fixture {
	fixture := NewS3Fixture()
	fixture.sourceBucket = bucket
	fixture.dashBucket = bucket
	return fixture
}

// SetSource stores a source object.
func (s *S3Fixture) SetSource(key string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sources[key] = slices.Clone(data)
}

// Source returns a stored source object.
func (s *S3Fixture) Source(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.sources[key]
	return data, ok
}

// SourceKeys returns the sorted source keys.
func (s *S3Fixture) SourceKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.sources))
}

// SetFailGetCount makes the next n GETs fail with 503 SlowDown.
func (s *S3Fixture) SetFailGetCount(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failGets = n
}

// Downloads returns a copy of the recorded GETs in order.
func (s *S3Fixture) Downloads() []Download {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.downloads)
}

// Uploads returns the uploaded keys in upload order.
func (s *S3Fixture) Uploads() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.uploads)
}

// Output returns the stored body for an uploaded key.
func (s *S3Fixture) Output(key string) (Output, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, ok := s.outputs[key]
	return out, ok
}

// WaitForDownloads blocks until at least count GETs were recorded or timeout
// expires, and reports whether the count was reached.
func (s *S3Fixture) WaitForDownloads(count int, timeout time.Duration) bool {
	return waitUntil(&s.mu, &s.changed, func() bool { return len(s.downloads) >= count }, timeout)
}

// Handler returns the path-style S3 HTTP handler.
func (s *S3Fixture) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		query := r.URL.Query()
		if query.Has("uploads") || query.Has("uploadId") {
			s.writeMultipart(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			s.readSource(w, r)
		case http.MethodPut:
			s.writeOutput(w, r)
		default:
			http.Error(w, "Unsupported method", http.StatusNotImplemented)
		}
	})
}

func coordinates(r *http.Request) (bucket, key string) {
	raw := r.URL.EscapedPath()
	path, err := url.PathUnescape(raw)
	if err != nil {
		path = raw
	}
	path = strings.TrimLeft(path, "/")
	bucket, key, _ = strings.Cut(path, "/")
	return bucket, key
}

func authenticated(r *http.Request, accessKey string) bool {
	return strings.Contains(r.Header.Get("Authorization"), "Credential="+accessKey+"/")
}

func respondS3(w http.ResponseWriter, r *http.Request, status int, content []byte, headers map[string]string) {
	h := w.Header()
	h.Set("Content-Length", strconv.Itoa(len(content)))
	h.Set("Connection", "close")
	for key, value := range headers {
		h.Set(key, value)
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead && len(content) > 0 {
		_, _ = w.Write(content)
	}
}

func s3Error(w http.ResponseWriter, r *http.Request, status int, code string) {
	respondS3(w, r, status, []byte("<Error><Code>"+code+"</Code></Error>"),
		map[string]string{"Content-Type": "application/xml"})
}

func (s *S3Fixture) readSource(w http.ResponseWriter, r *http.Request) {
	bucket, key := coordinates(r)
	if bucket != s.sourceBucket || !strings.HasPrefix(key, "source/") || !s.allowed(r, bucket, key, SourceID, false) {
		s3Error(w, r, 403, "AccessDenied")
		return
	}
	data, ok := s.Source(key)
	if !ok {
		s3Error(w, r, 404, "NoSuchKey")
		return
	}
	objectETag := ETag(data)
	var condition *string
	if values := r.Header.Values("If-Match"); len(values) > 0 {
		condition = &values[0]
		if *condition != objectETag {
			s3Error(w, r, 412, "PreconditionFailed")
			return
		}
	}
	if r.Method == http.MethodGet {
		s.mu.Lock()
		s.downloads = append(s.downloads, Download{Key: key, IfMatch: condition})
		fail := s.failGets > 0
		if fail {
			s.failGets--
		}
		close(s.changed)
		s.changed = make(chan struct{})
		s.mu.Unlock()
		if fail || !s.AllowGet.Wait(15*time.Second) {
			s3Error(w, r, 503, "SlowDown")
			return
		}
	}
	s.mu.Lock()
	throttle := s.throttle
	s.mu.Unlock()
	if throttle > 0 && r.Method == http.MethodGet {
		h := w.Header()
		h.Set("Content-Length", strconv.Itoa(len(data)))
		h.Set("ETag", objectETag)
		h.Set("Content-Type", "application/octet-stream")
		w.WriteHeader(200)
		chunk := max(1, throttle/10)
		for offset := 0; offset < len(data); offset += chunk {
			if _, err := w.Write(data[offset:min(len(data), offset+chunk)]); err != nil {
				return
			}
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			time.Sleep(100 * time.Millisecond)
		}
		return
	}
	respondS3(w, r, 200, data, map[string]string{
		"ETag": objectETag, "Content-Type": "application/octet-stream",
	})
}

func (s *S3Fixture) writeOutput(w http.ResponseWriter, r *http.Request) {
	bucket, key := coordinates(r)
	if r.Header.Get("Content-Length") == "" || r.ContentLength < 0 {
		s3Error(w, r, 400, "MissingContentLength")
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, r.ContentLength))
	if err != nil || int64(len(data)) != r.ContentLength {
		s3Error(w, r, 400, "IncompleteBody")
		return
	}
	if bucket != s.dashBucket || !strings.HasPrefix(key, "dash/") || !s.allowed(r, bucket, key, PlaybackID, true) {
		s3Error(w, r, 403, "AccessDenied")
		return
	}
	s.mu.Lock()
	if s.failPutsTemporarily > 0 {
		s.failPutsTemporarily--
		s.mu.Unlock()
		s3Error(w, r, 503, "SlowDown")
		return
	}
	if s.failPuts > 0 {
		s.failPuts--
		s.mu.Unlock()
		s3Error(w, r, 403, "AccessDenied")
		return
	}
	s.uploads = append(s.uploads, key)
	s.outputs[key] = Output{Data: data, ContentType: r.Header.Get("Content-Type")}
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
	respondS3(w, r, 200, nil, map[string]string{"ETag": ETag(data)})
}

func (s *S3Fixture) writeMultipart(w http.ResponseWriter, r *http.Request) {
	bucket, key := coordinates(r)
	if bucket != s.dashBucket || !strings.HasPrefix(key, "dash/") || !s.allowed(r, bucket, key, PlaybackID, true) {
		s3Error(w, r, 403, "AccessDenied")
		return
	}
	q := r.URL.Query()
	uploadID := q.Get("uploadId")
	partNumber, _ := strconv.Atoi(q.Get("partNumber"))
	call := MultipartCall{PartNumber: partNumber, Size: r.ContentLength, Token: r.Header.Get("X-Amz-Security-Token")}
	if r.Method == http.MethodPut {
		if partNumber < 1 || r.ContentLength < 0 || r.ContentLength > 64<<20 {
			s3Error(w, r, 400, "InvalidPart")
			return
		}
		call.Action = "part"
		s.mu.Lock()
		s.multipartCalls = append(s.multipartCalls, call)
		s.mu.Unlock()
		data := make([]byte, int(r.ContentLength))
		if _, err := io.ReadFull(r.Body, data); err != nil {
			s3Error(w, r, 400, "IncompleteBody")
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		upload := s.multipart[uploadID]
		if upload == nil || upload.key != key {
			s3Error(w, r, 404, "NoSuchUpload")
			return
		}
		if s.failParts[partNumber] > 0 {
			s.failParts[partNumber]--
			s3Error(w, r, 503, "SlowDown")
			return
		}
		upload.parts[partNumber] = data
		respondS3(w, r, 200, nil, map[string]string{"ETag": ETag(data)})
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method == http.MethodPost && q.Has("uploads") {
		call.Action = "create"
		s.multipartCalls = append(s.multipartCalls, call)
		s.nextUploadID++
		uploadID := strconv.Itoa(s.nextUploadID)
		s.multipart[uploadID] = &multipartUpload{key: key, contentType: r.Header.Get("Content-Type"), parts: map[int][]byte{}}
		respondS3(w, r, 200, []byte("<InitiateMultipartUploadResult><UploadId>"+uploadID+"</UploadId></InitiateMultipartUploadResult>"),
			map[string]string{"Content-Type": "application/xml"})
		return
	}
	upload := s.multipart[uploadID]
	if upload == nil || upload.key != key {
		s3Error(w, r, 404, "NoSuchUpload")
		return
	}
	switch r.Method {
	case http.MethodDelete:
		call.Action = "abort"
		s.multipartCalls = append(s.multipartCalls, call)
		delete(s.multipart, uploadID)
		respondS3(w, r, 204, nil, nil)
	case http.MethodPost:
		call.Action = "complete"
		s.multipartCalls = append(s.multipartCalls, call)
		if err := s.completeMultipart(r, upload); err != nil {
			s3Error(w, r, 400, "InvalidPart")
			return
		}
		delete(s.multipart, uploadID)
		respondS3(w, r, 200, []byte("<CompleteMultipartUploadResult/>"), map[string]string{"Content-Type": "application/xml"})
	default:
		http.Error(w, "Unsupported method", http.StatusNotImplemented)
	}
}

func (s *S3Fixture) completeMultipart(r *http.Request, upload *multipartUpload) error {
	var request struct {
		Parts []struct {
			Number int `xml:"PartNumber"`
			ETag   string
		} `xml:"Part"`
	}
	if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
		return err
	}
	if len(request.Parts) == 0 || len(request.Parts) != len(upload.parts) {
		return io.ErrUnexpectedEOF
	}
	var size int
	for index, part := range request.Parts {
		data, ok := upload.parts[part.Number]
		if !ok || part.Number != index+1 || part.ETag != ETag(data) {
			return io.ErrUnexpectedEOF
		}
		size += len(data)
	}
	data := make([]byte, 0, size)
	for _, part := range request.Parts {
		data = append(data, upload.parts[part.Number]...)
	}
	s.outputs[upload.key] = Output{Data: data, ContentType: upload.contentType}
	s.uploads = append(s.uploads, upload.key)
	close(s.changed)
	s.changed = make(chan struct{})
	return nil
}
