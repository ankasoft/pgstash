package store

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const (
	// partSize is the memory used per upload. R2 requires all parts but the
	// last to have the same size.
	partSize = 16 << 20
	// requestTimeout covers one request including its retries, so a stalled
	// connection can't hang a backup forever.
	requestTimeout = 20 * time.Minute
)

// S3Config holds the settings of an S3 compatible bucket.
type S3Config struct {
	Endpoint        string // empty for AWS
	Region          string
	Bucket          string
	PathStyle       bool
	AccessKeyID     string
	SecretAccessKey string
	MaxAttempts     int // per request, 0 for the default
}

// S3 is a Store backed by an S3 compatible service.
type S3 struct {
	client *s3.Client
	bucket string
}

// NewS3 returns a store for the given bucket. It makes no requests.
func NewS3(c S3Config) *S3 { return newS3(c, nil) }

// NewS3Via is for tests: it signs requests for the real endpoint, but sends
// them as plain HTTP to the proxy at addr.
func NewS3Via(c S3Config, addr string) *S3 {
	return newS3(c, func(r *http.Request) { r.URL.Scheme, r.URL.Host = "http", addr })
}

type redirect struct {
	change func(*http.Request)
	next   interface {
		Do(*http.Request) (*http.Response, error)
	}
}

func (t redirect) Do(r *http.Request) (*http.Response, error) {
	if r.Host == "" {
		r.Host = r.URL.Host
	}
	t.change(r)
	return t.next.Do(r)
}

func newS3(c S3Config, change func(*http.Request)) *S3 {
	attempts := c.MaxAttempts
	if attempts == 0 {
		// Starting a large upload again costs the server far more than waiting,
		// so ride out several minutes of trouble.
		attempts = 40
	}
	hc := awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) {
		t.ResponseHeaderTimeout = 2 * time.Minute
		if t.TLSClientConfig == nil {
			t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		t.TLSClientConfig.RootCAs = systemAndBundledRoots()
	})
	client := s3.New(s3.Options{
		Region:       c.Region,
		Credentials:  credentials.NewStaticCredentialsProvider(c.AccessKeyID, c.SecretAccessKey, ""),
		UsePathStyle: c.PathStyle,
		HTTPClient:   hc,
		Retryer: retry.NewStandard(func(o *retry.StandardOptions) {
			o.MaxAttempts = attempts
			o.MaxBackoff = 20 * time.Second
			// The default limiter gives up long before MaxAttempts.
			o.RateLimiter = ratelimit.None
			// Waiting doesn't fix a certificate.
			o.Retryables = append([]retry.IsErrorRetryable{retry.IsErrorRetryableFunc(func(err error) aws.Ternary {
				var ce *tls.CertificateVerificationError
				if errors.As(err, &ce) {
					return aws.FalseTernary
				}
				return aws.UnknownTernary
			})}, o.Retryables...)
		}),
		// The SDK adds CRC32 trailers by default, which not every compatible
		// service accepts. We send Content-MD5 instead, and verify SHA-256
		// ourselves on the way back.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}, func(o *s3.Options) {
		if c.Endpoint != "" {
			o.BaseEndpoint = aws.String(c.Endpoint)
		}
		if change != nil {
			o.HTTPClient = redirect{change, hc}
		}
	})
	return &S3{client: client, bucket: c.Bucket}
}

type s3Writer struct {
	s        *S3
	ctx      context.Context
	key      string
	buf      []byte
	uploadID *string
	parts    []types.CompletedPart
	size     int64
	done     bool
}

func (s *S3) Create(ctx context.Context, key string) (Writer, error) {
	return &s3Writer{s: s, ctx: ctx, key: key}, nil
}

func (w *s3Writer) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		if w.buf == nil {
			w.buf = make([]byte, 0, partSize)
		}
		// Flush only when more data follows, so small objects need one request.
		if len(w.buf) == partSize {
			if err := w.flush(); err != nil {
				return n - len(p), err
			}
		}
		k := min(len(p), partSize-len(w.buf))
		w.buf = append(w.buf, p[:k]...)
		p = p[k:]
	}
	return n, nil
}

func md5sum(b []byte) *string {
	sum := md5.Sum(b)
	return aws.String(base64.StdEncoding.EncodeToString(sum[:]))
}

func (w *s3Writer) flush() error {
	ctx, cancel := context.WithTimeout(w.ctx, requestTimeout)
	defer cancel()
	if w.uploadID == nil {
		out, err := w.s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &w.s.bucket, Key: &w.key})
		if err != nil {
			return fmt.Errorf("start upload of %s: %w", w.key, err)
		}
		w.uploadID = out.UploadId
	}
	num := int32(len(w.parts) + 1)
	out, err := w.s.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket: &w.s.bucket, Key: &w.key, UploadId: w.uploadID, PartNumber: &num,
		Body: bytes.NewReader(w.buf), ContentLength: aws.Int64(int64(len(w.buf))), ContentMD5: md5sum(w.buf),
	})
	if err != nil {
		return fmt.Errorf("upload part %d of %s: %w", num, w.key, err)
	}
	w.parts = append(w.parts, types.CompletedPart{ETag: out.ETag, PartNumber: &num})
	w.size += int64(len(w.buf))
	w.buf = w.buf[:0]
	return nil
}

func (w *s3Writer) Commit() error {
	if w.done {
		return errors.New("object already committed")
	}
	var err error
	if w.uploadID == nil {
		ctx, cancel := context.WithTimeout(w.ctx, requestTimeout)
		defer cancel()
		_, err = w.s.client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: &w.s.bucket, Key: &w.key, Body: bytes.NewReader(w.buf),
			ContentLength: aws.Int64(int64(len(w.buf))), ContentMD5: md5sum(w.buf),
		})
		w.size = int64(len(w.buf))
	} else {
		if len(w.buf) > 0 {
			if err := w.flush(); err != nil {
				return err
			}
		}
		ctx, cancel := context.WithTimeout(w.ctx, requestTimeout)
		defer cancel()
		_, err = w.s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
			Bucket: &w.s.bucket, Key: &w.key, UploadId: w.uploadID,
			MultipartUpload: &types.CompletedMultipartUpload{Parts: w.parts},
		})
	}
	// Don't trust the reply alone, in either direction. If the reply to a
	// successful request is lost, the retry fails: a locked object can't be
	// written again, and a finished upload no longer exists. Nobody else writes
	// to this key, and storage has checked the MD5 of what it received, so an
	// object of the right size is ours.
	o, serr := w.s.Stat(w.ctx, w.key)
	if err != nil && (serr != nil || o.Size != w.size) {
		return fmt.Errorf("finish upload of %s: %w", w.key, err)
	}
	if serr != nil {
		return fmt.Errorf("check uploaded object %s: %w", w.key, serr)
	}
	w.done, w.buf = true, nil
	if o.Size != w.size {
		return fmt.Errorf("uploaded object %s has %d bytes, expected %d", w.key, o.Size, w.size)
	}
	return nil
}

func (w *s3Writer) Abort() error {
	if w.done || w.uploadID == nil {
		return nil
	}
	w.done = true
	// The backup's own context may already be cancelled.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(w.ctx), 30*time.Second)
	defer cancel()
	_, err := w.s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: &w.s.bucket, Key: &w.key, UploadId: w.uploadID})
	return err
}

func notFound(err error) error {
	var re *awshttp.ResponseError
	if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound {
		var nb *types.NoSuchBucket
		if !errors.As(err, &nb) {
			return ErrNotFound
		}
	}
	return err
}

func (s *S3) Open(ctx context.Context, key string, offset int64) (io.ReadCloser, error) {
	in := &s3.GetObjectInput{Bucket: &s.bucket, Key: &key}
	if offset > 0 {
		in.Range = aws.String(fmt.Sprintf("bytes=%d-", offset))
	}
	out, err := s.client.GetObject(ctx, in)
	if err != nil {
		return nil, notFound(err)
	}
	return out.Body, nil
}

func (s *S3) Stat(ctx context.Context, key string) (Object, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return Object{}, notFound(err)
	}
	return Object{key, aws.ToInt64(out.ContentLength), aws.ToTime(out.LastModified)}, nil
}

func (s *S3) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	p := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, o := range page.Contents {
			out = append(out, Object{aws.ToString(o.Key), aws.ToInt64(o.Size), aws.ToTime(o.LastModified)})
		}
	}
	return out, nil
}

func (s *S3) Folders(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	p := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix, Delimiter: aws.String("/")})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, c := range page.CommonPrefixes {
			out = append(out, strings.TrimSuffix(strings.TrimPrefix(aws.ToString(c.Prefix), prefix), "/"))
		}
	}
	return out, nil
}

// Refused reports whether storage understood a request but doesn't allow it, for
// example because the object is locked or the key lacks a permission.
func Refused(err error) bool {
	var re *awshttp.ResponseError
	return errors.As(err, &re) && (re.HTTPStatusCode() == http.StatusForbidden || re.HTTPStatusCode() == http.StatusConflict)
}

func (s *S3) Delete(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	return err
}
