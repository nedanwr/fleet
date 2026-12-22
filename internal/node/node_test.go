package node

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/transport"
)

func TestNormalizeURL(t *testing.T) {
	cases := map[string]string{
		"fleet":                            "http://fleet",
		"fleet.tail1234.ts.net":            "http://fleet.tail1234.ts.net",
		"https://fleet.tail1234.ts.net/":   "https://fleet.tail1234.ts.net",
		"http://100.64.0.1:8080/some/path": "http://100.64.0.1:8080",
	}
	for in, want := range cases {
		got, err := NormalizeURL(in)
		if err != nil || got != want {
			t.Errorf("NormalizeURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "ftp://fleet", "http://"} {
		if _, err := NormalizeURL(bad); err == nil {
			t.Errorf("NormalizeURL(%q): expected error", bad)
		}
	}
}

// TestTailnetHTTP checks which saved HTTPS addresses a node falls back from
// to HTTP: only tailnet ones, whose traffic the tailnet encrypts.
func TestTailnetHTTP(t *testing.T) {
	for in, want := range map[string]string{
		"https://fleet.tail1234.ts.net":     "http://fleet.tail1234.ts.net",
		"https://Fleet.tail1234.TS.NET:443": "http://Fleet.tail1234.TS.NET",
		"https://fleet.tail1234.ts.net.":    "http://fleet.tail1234.ts.net.",
		"https://100.101.102.103:8443":      "http://100.101.102.103",
		"https://[fd7a:115c:a1e0::1]":       "http://[fd7a:115c:a1e0::1]",
		"http://fleet.tail1234.ts.net":      "",
		"https://fleet":                     "",
		"https://fleet.example.com":         "",
		"https://192.168.1.5":               "",
		"https://[2001:db8::1]":             "",
	} {
		if got := tailnetHTTP(in); got != want {
			t.Errorf("tailnetHTTP(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBackoff(t *testing.T) {
	b := backoff{min: 100 * time.Millisecond, max: time.Second}
	for i := range 10 {
		d := b.next()
		if d > time.Second || d < 50*time.Millisecond {
			t.Fatalf("step %d: %v out of range", i, d)
		}
		if i > 5 && d < 500*time.Millisecond {
			t.Fatalf("step %d: %v did not reach the cap", i, d)
		}
	}
	b.reset(999 * time.Millisecond) // a flapping session keeps the delays
	if d := b.next(); d < 500*time.Millisecond {
		t.Fatalf("after short session: %v", d)
	}
	b.reset(time.Second)
	if d := b.next(); d > 100*time.Millisecond {
		t.Fatalf("after reset: %v", d)
	}
	unset := backoff{n: 5, max: -1} // an unset cap means a minute, not zero
	if unset.reset(time.Second); unset.n == 0 {
		t.Fatal("short session reset the backoff with an unset cap")
	}
}

// The collector reads this machine: memory, disks and uptime, then rates
// from the second sample on.
func TestSample(t *testing.T) {
	var s sampler
	if m := s.sample(); m.CPU != nil || m.NetIn != 0 {
		t.Fatalf("first sample has rates: %+v", m)
	}
	var m gateway.Metrics // macOS updates CPU ticks in bursts, up to 1 s apart
	for end := time.Now().Add(3 * time.Second); m.CPU == nil && time.Now().Before(end); m = s.sample() {
		time.Sleep(200 * time.Millisecond)
	}
	if m.CPU == nil {
		t.Fatalf("no CPU in the second sample: %+v", m)
	}
	t.Logf("%+v cpu=%v", m, *m.CPU)
	if m.MemTotal == 0 || m.MemUsed > m.MemTotal || m.MemUsed+m.MemAvail != m.MemTotal || m.Uptime <= 0 {
		t.Fatalf("sample %+v", m)
	}
	// A Linux container may have no filesystem on a block device.
	if len(m.Disks) == 0 && runtime.GOOS != "linux" {
		t.Fatal("no disks")
	}
	if (len(m.Load) == 3) != (runtime.GOOS != "windows") {
		t.Fatalf("load %v on %s", m.Load, runtime.GOOS)
	}
	s.prev = counters{} // a failed reading
	if m := s.sample(); m.CPU != nil {
		t.Fatalf("CPU %v after a failed reading: the average since boot", *m.CPU)
	}

	// Only interfaces in both readings whose counters didn't go down count:
	// not one that appears with its history (c), goes (b), or resets (d's out).
	from := map[string][2]uint64{"a": {100, 100}, "b": {5e9, 5e9}, "d": {0, 5e9}}
	to := map[string][2]uint64{"a": {300, 200}, "c": {3e10, 3e10}, "d": {200, 1}}
	if in, out := rate(from, to, 0, 2), rate(from, to, 1, 2); in != 200 || out != 50 {
		t.Fatalf("rates %v in, %v out; want 200, 50", in, out)
	}

	// The plane takes 64 disks with paths of up to 1024 bytes: the largest.
	var ds []gateway.Disk
	for i := range 70 {
		ds = append(ds, gateway.Disk{Path: strings.Repeat("d", 1+i/69*1024), Total: uint64(i)})
	}
	ds = append(ds, gateway.Disk{Path: "/\xff", Total: 100}) // JSON would grow it
	if ds = capDisks(ds); len(ds) != 64 || ds[0].Total != 68 || ds[63].Total != 5 {
		t.Fatalf("%d disks, from %d to %d", len(ds), ds[0].Total, ds[len(ds)-1].Total)
	}
	for i := range ds {
		ds[i].Path = strings.Repeat(`"`, 1000) // escaped to \"
	}
	if b, _ := json.Marshal(capDisks(ds)); len(b) > 32<<10 || len(b) < 30<<10 || !strings.Contains(string(b), `"total":68`) {
		t.Fatalf("%d bytes of disks", len(b))
	}
}

// Linux disks come from mountinfo: each device's whole filesystem first,
// then shorter paths; no snaps, network, FUSE or memory filesystems.
func TestLocalMounts(t *testing.T) {
	cases := map[string]struct{ mountinfo, want string }{
		"ext4 with EFI, LVM and a bind mount": {`22 1 8:2 / / rw shared:1 - ext4 /dev/sda2 rw
23 22 8:2 /srv/www /var/www rw shared:1 - ext4 /dev/sda2 rw
24 22 8:1 / /boot/efi rw shared:2 - vfat /dev/sda1 rw
25 22 253:0 / /var/lib/db rw shared:3 - xfs /dev/mapper/vg-db rw
26 22 7:3 / /snap/core/17 ro shared:4 - squashfs /dev/loop3 ro
27 22 0:50 / /mnt/my\040box rw shared:5 - fuse.sshfs me@box:/ rw
28 22 0:60 / /mnt/nfs rw - nfs4 nas:/export rw
29 22 0:25 / /tmp rw - tmpfs tmpfs rw
`, "8:2 / | 8:1 /boot/efi | 253:0 /var/lib/db | 8:2 /var/www"},
		"btrfs subvolumes and zfs datasets": {`22 1 0:31 /@ / rw - btrfs /dev/nvme0n1p2 rw,subvol=/@
23 22 0:31 /@home /home rw - btrfs /dev/nvme0n1p2 rw,subvol=/@home
24 22 0:45 / /tank rw - zfs tank rw
25 24 0:46 / /tank/home rw - zfs tank/home rw
`, "0:45 /tank | 0:46 /tank/home | 0:31 / | 0:31 /home"},
		"container": {`500 400 0:52 / / rw - overlay overlay rw
501 500 8:1 /var/lib/docker/containers/c1/hosts /etc/hosts rw - ext4 /dev/sda1 rw
`, "8:1 /etc/hosts"},
		"overmount and a path with a no-break space": {`22 1 8:5 / /data rw - ext4 /dev/sdb1 rw
23 22 8:6 / /data rw - xfs /dev/sdc1 rw
24 22 8:8 / /scratch rw - ext4 /dev/sde1 rw
25 24 0:40 / /scratch rw - tmpfs tmpfs rw
26 22 8:7 / /foo bar rw - ext4 /dev/sdd1 rw
`, "8:6 /data | 8:7 /foo\u00a0bar"},
	}
	for name, c := range cases {
		var got []string
		for _, m := range localMounts(c.mountinfo) {
			got = append(got, m.dev+" "+m.path)
		}
		if g := strings.Join(got, " | "); g != c.want {
			t.Errorf("%s:\n got %s\nwant %s", name, g, c.want)
		}
	}
}

// A plane older than beta.6 answers node.metrics as an unknown method: the
// node stops sending them and keeps the session.
func TestMetricsOldPlane(t *testing.T) {
	calls := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn := transport.Wrap(ws)
		for {
			f, err := conn.Recv(r.Context())
			if err != nil {
				return
			}
			if f.Kind == proto.KindRequest {
				calls <- f.Method
				conn.Send(r.Context(), proto.Fail(f.ID, proto.Errorf(proto.CodeUnsupported, "unknown method %q", f.Method)))
			}
		}
	}))
	defer srv.Close()
	ws, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{conn: transport.Wrap(ws), ids: proto.NewIDs(proto.RoleNode), inbound: map[uint64]*inbound{},
		ctx: ctx, cancel: cancel, done: make(chan struct{})}
	go s.readLoop(time.Minute)
	defer s.Close()

	c := &Client{Logger: slog.New(slog.DiscardHandler), MetricsInterval: 10 * time.Millisecond}
	stopped := make(chan struct{})
	go func() { c.pushMetrics(context.Background(), s, make(chan struct{}, 1)); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("still sending metrics to a plane that refused them")
	}
	if n := len(calls); n != 1 || <-calls != gateway.MethodMetrics {
		t.Fatalf("%d calls", n)
	}
	select {
	case <-s.Done():
		t.Fatalf("session ended: %v", s.Err())
	default:
	}
}
