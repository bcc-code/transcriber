// Package objstore moves job inputs and outputs to and from S3-compatible
// storage (AWS S3, Garage, MinIO), for transcribers that can't mount the
// storage the files live on. Files are named by s3://bucket/key URLs; the
// endpoint is configured once for the whole process.
package objstore

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Scheme prefixes every object URL.
const Scheme = "s3://"

// IsURL reports whether s names an object rather than a local path.
func IsURL(s string) bool { return strings.HasPrefix(s, Scheme) }

// URL is a parsed s3://bucket/key. Key may be empty for a bucket root used as
// an output prefix.
type URL struct {
	Bucket string
	Key    string
}

// Parse reads s3://bucket/key.
func Parse(s string) (URL, error) {
	rest, ok := strings.CutPrefix(s, Scheme)
	if !ok {
		return URL{}, fmt.Errorf("%q is not an %s URL", s, Scheme)
	}
	bucket, key, _ := strings.Cut(rest, "/")
	if bucket == "" {
		return URL{}, fmt.Errorf("%q has no bucket", s)
	}
	return URL{Bucket: bucket, Key: strings.Trim(key, "/")}, nil
}

func (u URL) String() string {
	if u.Key == "" {
		return Scheme + u.Bucket
	}
	return Scheme + u.Bucket + "/" + u.Key
}

// Join returns the object name under u, which is used as a prefix.
func (u URL) Join(name string) URL {
	// The leading "/" makes path.Join drop any ".." that would climb above u.
	return URL{Bucket: u.Bucket, Key: strings.TrimPrefix(path.Join(u.Key, path.Join("/", name)), "/")}
}

// Base is the last element of the key.
func (u URL) Base() string { return path.Base(u.Key) }

type Config struct {
	// Endpoint is the S3 API's base URL, e.g. https://s3.example.com. A bare
	// host:port is taken as HTTPS.
	Endpoint string
	// Region must match the server's; Garage defaults to "garage". Empty asks
	// the server.
	Region string
	// AccessKey and SecretKey; when both are empty they are read from
	// AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY.
	AccessKey string
	SecretKey string
}

// Client reads and writes objects on one S3 endpoint.
type Client struct {
	mc *minio.Client
}

func New(cfg Config) (*Client, error) {
	endpoint := cfg.Endpoint
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("s3 endpoint %q: want https://host[:port]", cfg.Endpoint)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("s3 endpoint %q: scheme must be http or https", cfg.Endpoint)
	}
	if strings.Trim(u.Path, "/") != "" {
		return nil, fmt.Errorf("s3 endpoint %q: must not have a path", cfg.Endpoint)
	}

	creds := credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, "")
	if cfg.AccessKey == "" && cfg.SecretKey == "" {
		creds = credentials.NewEnvAWS()
	}
	mc, err := minio.New(u.Host, &minio.Options{
		Creds:  creds,
		Secure: u.Scheme == "https",
		Region: cfg.Region,
		// Garage and most self-hosted stores don't serve bucket subdomains.
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		return nil, fmt.Errorf("s3 client: %w", err)
	}
	return &Client{mc: mc}, nil
}

// Download writes the object at src to the local file dst, readable by
// everyone so sidecar containers running as other users can open it.
func (c *Client) Download(ctx context.Context, src, dst string) error {
	u, err := Parse(src)
	if err != nil {
		return err
	}
	if u.Key == "" {
		return fmt.Errorf("%s names a bucket, not a file", src)
	}
	if err := c.mc.FGetObject(ctx, u.Bucket, u.Key, dst, minio.GetObjectOptions{}); err != nil {
		var resp minio.ErrorResponse
		if errors.As(err, &resp) && resp.Code == minio.NoSuchKey {
			return fmt.Errorf("download %s: no such file", src)
		}
		return fmt.Errorf("download %s: %w", src, err)
	}
	return os.Chmod(dst, 0o644)
}

// Upload stores the local file src as the object dst.
func (c *Client) Upload(ctx context.Context, src, dst string) error {
	u, err := Parse(dst)
	if err != nil {
		return err
	}
	if u.Key == "" {
		return fmt.Errorf("%s names a bucket, not a file", dst)
	}
	opts := minio.PutObjectOptions{ContentType: contentType(src)}
	if _, err := c.mc.FPutObject(ctx, u.Bucket, u.Key, src, opts); err != nil {
		return fmt.Errorf("upload %s: %w", dst, err)
	}
	return nil
}

func contentType(name string) string {
	switch ext := strings.ToLower(filepath.Ext(name)); ext {
	case ".srt":
		return "application/x-subrip"
	case ".vtt":
		return "text/vtt"
	default:
		if t := mime.TypeByExtension(ext); t != "" {
			return t
		}
		return "application/octet-stream"
	}
}
