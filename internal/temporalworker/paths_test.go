package temporalworker

import "testing"

func TestParseDrives(t *testing.T) {
	d, err := ParseDrives(" isilon=/mnt/isilon , temp=/mnt/temp/ ,")
	if err != nil {
		t.Fatal(err)
	}
	if d["isilon"] != "/mnt/isilon" || d["temp"] != "/mnt/temp" || len(d) != 2 {
		t.Fatalf("got %v", d)
	}
	for _, bad := range []string{"isilon", "=/mnt", "temp=relative"} {
		if _, err := ParseDrives(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestLocal(t *testing.T) {
	d := Drives{"temp": "/mnt/temp"}
	for _, p := range []string{"workflows/a.wav", "/workflows/a.wav"} {
		got, err := d.Local(Path{Drive: "temp", Path: p})
		if err != nil || got != "/mnt/temp/workflows/a.wav" {
			t.Errorf("%q: got %q, %v", p, got, err)
		}
	}
	if _, err := d.Local(Path{Drive: "temp", Path: "../etc/passwd"}); err == nil {
		t.Error("a path out of its drive must be refused")
	}
	if _, err := d.Local(Path{Drive: "isilon", Path: "a"}); err == nil {
		t.Error("an unknown drive must be refused")
	}
}

func TestFromLocalPicksTheDeepestMount(t *testing.T) {
	d := Drives{"outer": "/mnt", "temp": "/mnt/temp"}
	got, err := d.FromLocal("/mnt/temp/out/a.json")
	if err != nil || got != (Path{Drive: "temp", Path: "out/a.json"}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := d.FromLocal("/mnt2/x"); err == nil {
		t.Fatal("a file on no drive must be refused")
	}
}
