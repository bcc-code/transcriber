package objstore

import "testing"

func TestParse(t *testing.T) {
	for in, want := range map[string]URL{
		"s3://bucket/a/b.wav": {Bucket: "bucket", Key: "a/b.wav"},
		"s3://bucket/prefix/": {Bucket: "bucket", Key: "prefix"},
		"s3://bucket":         {Bucket: "bucket"},
	} {
		got, err := Parse(in)
		if err != nil || got != want {
			t.Errorf("Parse(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"/mnt/a.wav", "s3://", "s3:///key", "https://x/y"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q): want an error", bad)
		}
	}
}

func TestJoinStaysUnderPrefix(t *testing.T) {
	base := URL{Bucket: "b", Key: "runs/1"}
	for name, want := range map[string]string{
		"out/a.json":       "s3://b/runs/1/out/a.json",
		"../../escape.txt": "s3://b/runs/1/escape.txt",
		"/abs.txt":         "s3://b/runs/1/abs.txt",
	} {
		if got := base.Join(name).String(); got != want {
			t.Errorf("Join(%q) = %s, want %s", name, got, want)
		}
	}
	if got := (URL{Bucket: "b"}).Join("a.txt").String(); got != "s3://b/a.txt" {
		t.Errorf("join on bucket root = %s", got)
	}
}

func TestNewChecksTheEndpoint(t *testing.T) {
	for _, ok := range []string{"https://s3.example.com", "http://garage:3900", "s3.example.com:3900"} {
		if _, err := New(Config{Endpoint: ok, AccessKey: "k", SecretKey: "s"}); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"ftp://x", "https://x/path", "https://"} {
		if _, err := New(Config{Endpoint: bad}); err == nil {
			t.Errorf("%s: want an error", bad)
		}
	}
}
