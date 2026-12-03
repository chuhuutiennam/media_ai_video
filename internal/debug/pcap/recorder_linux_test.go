//go:build linux

package pcap

// Các test này mở AF_PACKET trên lo nên cần CAP_NET_RAW; không có quyền thì bỏ qua. Chạy thật:
//
//	go test -c -o pcap.test ./internal/debug/pcap && sudo setcap cap_net_raw+ep pcap.test && ./pcap.test -test.v
//
// Các test dùng interface dummy (down/up, xoá rồi tạo lại) chỉ chạy bằng root.

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/gopacket/pcapgo"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// blastSrcPort: cổng nguồn của blast, ngoài dải cổng của mọi test. Cổng nguồn tạm (32768–60999) có thể
// rơi vào dải: khi đó socket egress cũng bắt gói gửi đi và các cận theo số gói đã gửi sai (R2).
const blastSrcPort = 40590

func newLoRecorder(t *testing.T, cfg Config) *Recorder {
	t.Helper()
	if blastSrcPort >= cfg.PortMin && blastSrcPort <= cfg.PortMax {
		t.Fatalf("port range %d-%d contains the blast source port %d", cfg.PortMin, cfg.PortMax, blastSrcPort)
	}
	cfg.Interface = "lo"
	if cfg.OutputDir == "" {
		cfg.OutputDir = t.TempDir()
	}
	r, err := New(cfg)
	if err != nil {
		if errors.Is(err, syscall.EPERM) || strings.Contains(err.Error(), "operation not permitted") {
			t.Skipf("needs CAP_NET_RAW: %v", err)
		}
		t.Fatal(err)
	}
	t.Cleanup(r.Stop) // G7: test fail giữa chừng vẫn dừng recorder (Stop gọi lần nữa không làm gì)
	return r
}

// blast gửi các loạt burst datagram UDP 1200 byte (4 byte đầu là số thứ tự) tới 127.0.0.1:port, mỗi
// loạt cách nhau gap, như frame video lớn (IDR) đi thành chùm gói. Dừng sau bursts loạt (bursts < 0:
// tới khi stop đóng). Trả số gói đã gửi.
func blast(t *testing.T, port, burst, bursts int, gap time.Duration, stop <-chan struct{}) int {
	t.Helper()
	conn, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: blastSrcPort},
		&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Error(err)
		return 0
	}
	defer conn.Close()
	payload := make([]byte, 1200)
	sent := 0
	for n := 0; bursts < 0 || n < bursts; n++ {
		for i := 0; i < burst; i++ {
			binary.BigEndian.PutUint32(payload, uint32(sent))
			if _, err := conn.Write(payload); err == nil {
				sent++
			}
		}
		select {
		case <-stop:
			return sent
		case <-time.After(gap):
		}
	}
	return sent
}

// listen giữ cổng đích mở (không có ICMP port unreachable) và bỏ dữ liệu nhận được.
func listen(t *testing.T, port int) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			if _, err := conn.Read(buf); err != nil {
				return
			}
		}
	}()
}

// capturedSeqs đọc các file ingress-*.pcap trong dir, trả các số thứ tự (khác nhau) của datagram tới port.
func capturedSeqs(t *testing.T, dir string, port int) map[uint32]bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "ingress-*.pcap"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no ingress pcap in %s: %v", dir, err)
	}
	seqs := map[uint32]bool{}
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		r, err := pcapgo.NewReader(f)
		if err != nil {
			f.Close()
			t.Fatal(err)
		}
		for {
			data, _, err := r.ReadPacketData()
			if err == io.EOF {
				break
			}
			if err != nil {
				f.Close()
				t.Fatalf("%s: %v", path, err)
			}
			// Ethernet 14 + IPv4 20 + UDP 8 (lo, không có IP option).
			if len(data) >= 46 && int(binary.BigEndian.Uint16(data[36:])) == port {
				seqs[binary.BigEndian.Uint32(data[42:])] = true
			}
		}
		f.Close()
	}
	return seqs
}

// G1: Stop() trong lúc đang bắt gói. Bản cũ đóng socket (munmap ring) khi vòng đọc còn đọc ring
// nên tiến trình sập ("unexpected fault address"), tái hiện 5/5 lần.
func TestRecorderStopWhileCapturing(t *testing.T) {
	const port = 40610
	listen(t, port)
	for i := 0; i < 5; i++ {
		r := newLoRecorder(t, Config{PortMin: 40600, PortMax: 40620})
		r.Start()
		stop := make(chan struct{})
		done := make(chan int)
		go func() { done <- blast(t, port, 50, -1, time.Millisecond, stop) }()
		time.Sleep(300 * time.Millisecond)
		start := time.Now()
		r.Stop()
		took := time.Since(start)
		close(stop)
		<-done
		if st := r.Stats(); st.Packets == 0 {
			t.Fatalf("run %d: nothing captured: %+v", i, st)
		}
		if took > time.Second {
			t.Fatalf("run %d: Stop took %v", i, took)
		}
	}
}

// G2: lưu lượng liên tục (~10 gói/ms trong ~2 s) không bị kernel bỏ gói nào. Bản cũ dùng ring 1 block:
// mỗi lần block đó nằm ở user-space (tối đa 64 ms một lần) kernel không còn chỗ ghi và bỏ gói
// (probe với video thật: 12–16 gói mỗi lần, 3/3 lần).
func TestRecorderKeepsTrafficWithoutKernelDrops(t *testing.T) {
	const port = 40630
	listen(t, port)
	dir := t.TempDir()
	r := newLoRecorder(t, Config{OutputDir: dir, PortMin: 40600, PortMax: 40640})
	r.Start()
	sent := blast(t, port, 10, 2000, time.Millisecond, nil)
	time.Sleep(300 * time.Millisecond)
	r.Stop()
	st := r.Stats()
	got := capturedSeqs(t, dir, port)
	if st.KernelDropped != 0 || st.Dropped != 0 || len(got) != sent {
		t.Fatalf("sent %d, captured %d distinct; stats %+v", sent, len(got), st)
	}
}

// G3: gói kernel bỏ được đếm (Stats, log "capture stopped") và cảnh báo khi đang chạy. Gửi ~1.8 MB khi
// chưa Start (socket đã nhận vào ring nhưng chưa ai đọc): ring nhỏ nhất hợp lệ 2 x 128 KiB chắc chắn tràn.
func TestRecorderReportsKernelDrops(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	restore := zap.ReplaceGlobals(zap.New(core))
	defer restore()
	const port = 40650
	listen(t, port)
	r := newLoRecorder(t, Config{PortMin: 40600, PortMax: 40660, RingBlockSizeKB: 128, RingBlocks: 2})
	r.statsEvery = 100 * time.Millisecond
	sent := blast(t, port, 300, 5, 10*time.Millisecond, nil)
	r.Start()
	time.Sleep(400 * time.Millisecond)
	warned := logs.FilterMessage("pcap: packets dropped").All()
	r.Stop()
	st := r.Stats()
	// Trên lo mỗi gói đi qua AF_PACKET hai lần (gửi và nhận).
	if st.KernelDropped == 0 || st.KernelDropped > uint64(2*sent) || st.RingFreezes == 0 {
		t.Fatalf("sent %d into a 256 KiB ring nobody read: %+v", sent, st)
	}
	if len(warned) == 0 || warned[0].Level != zap.WarnLevel {
		t.Fatalf("want a 'pcap: packets dropped' warning while capturing, got %+v", warned)
	}
	stopped := logs.FilterMessage("pcap: capture stopped").All()
	if len(stopped) != 1 {
		t.Fatalf("capture stopped logs = %+v", stopped)
	}
	fields := stopped[0].ContextMap()
	if v, ok := fields["kernel_dropped"].(uint64); !ok || v != st.KernelDropped {
		t.Fatalf("capture stopped kernel_dropped = %#v, want %d", fields["kernel_dropped"], st.KernelDropped)
	}
	if v, ok := fields["ring_freezes"].(uint64); !ok || v != st.RingFreezes {
		t.Fatalf("capture stopped ring_freezes = %#v, want %d", fields["ring_freezes"], st.RingFreezes)
	}
}

// R4: ring nhỏ nhất hợp lệ vẫn ghi được datagram UDP lớn nhất, chỉ cắt theo snaplen. Block 64 KiB (bản
// trước cho phép) cắt frame 65549 byte còn 65406.
func TestRecorderSmallestRingKeepsLargestDatagram(t *testing.T) {
	const port = 40670
	listen(t, port)
	dir := t.TempDir()
	r := newLoRecorder(t, Config{OutputDir: dir, PortMin: 40660, PortMax: 40680, RingBlockSizeKB: 128, RingBlocks: 2})
	r.Start()
	conn, err := net.Dial("udp4", "127.0.0.1:40670")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(make([]byte, 65507)); err != nil { // payload UDP lớn nhất trên IPv4
		t.Fatal(err)
	}
	conn.Close()
	time.Sleep(300 * time.Millisecond)
	r.Stop()
	files, err := filepath.Glob(filepath.Join(dir, "ingress-*.pcap"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no ingress pcap: %v", err)
	}
	f, err := os.Open(files[0])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	pr, err := pcapgo.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for {
		_, ci, err := pr.ReadPacketData()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
		if want := min(ci.Length, int(r.cfg.snapLen())); ci.CaptureLength != want {
			t.Errorf("captured %d of %d bytes, want %d (snaplen)", ci.CaptureLength, ci.Length, want)
		}
	}
	if n == 0 {
		t.Fatal("datagram not captured")
	}
}

// dummyInterface tạo interface dummy pcapflap 10.250.0.1/24 (cần root) và recorder trên nó. Gói gửi tới
// 10.250.0.x đi ra qua AF_PACKET rồi bị dummy bỏ.
func dummyInterface(t *testing.T, cfg Config) (*Recorder, *observer.ObservedLogs) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a dummy interface")
	}
	core, logs := observer.New(zap.InfoLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	_ = exec.Command("ip", "link", "del", "pcapflap").Run()
	ipLink(t, "link", "add", "pcapflap", "type", "dummy")
	t.Cleanup(func() { _ = exec.Command("ip", "link", "del", "pcapflap").Run() })
	ipLink(t, "addr", "add", "10.250.0.1/24", "dev", "pcapflap")
	ipLink(t, "link", "set", "pcapflap", "up")
	cfg.Interface = "pcapflap"
	cfg.OutputDir = t.TempDir()
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Stop) // trước khi xoá interface (Cleanup chạy ngược thứ tự)
	return r, logs
}

func ipLink(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
		t.Fatalf("ip %v: %v %s", args, err, out)
	}
}

func flapDummy(t *testing.T) {
	t.Helper()
	ipLink(t, "link", "set", "pcapflap", "down")
	time.Sleep(300 * time.Millisecond)
	ipLink(t, "link", "set", "pcapflap", "up")
	time.Sleep(300 * time.Millisecond)
}

// sendDummy gửi n datagram size byte tới 10.250.0.2:40610 từ cổng nguồn ngoài dải, theo loạt 30 gói
// mỗi 10 ms (1200 byte: ~28 Mbps).
func sendDummy(t *testing.T, n, size int) int {
	t.Helper()
	conn, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 250, 0, 1), Port: blastSrcPort},
		&net.UDPAddr{IP: net.IPv4(10, 250, 0, 2), Port: 40610})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	payload := make([]byte, size)
	sent := 0
	for sent < n {
		for i := 0; i < 30 && sent < n; i++ {
			binary.BigEndian.PutUint32(payload, uint32(sent))
			if _, err := conn.Write(payload); err == nil {
				sent++
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return sent
}

// checkReopened: mỗi chiều cảnh báo đúng một lần và báo đã mở lại socket.
func checkReopened(t *testing.T, logs *observer.ObservedLogs) {
	t.Helper()
	for msg, level := range map[string]zapcore.Level{
		"pcap: capture socket error, reopening": zap.WarnLevel,
		"pcap: capture socket reopened":         zap.InfoLevel,
	} {
		perDirection := map[any]int{}
		for _, e := range logs.FilterMessage(msg).All() {
			if e.Level != level {
				t.Errorf("%q logged at %v, want %v", msg, e.Level, level)
			}
			perDirection[e.ContextMap()["direction"]]++
		}
		if perDirection["ingress"] != 1 || perDirection["egress"] != 1 {
			t.Errorf("%q per direction = %v, want one each; logs %+v", msg, perDirection, logs.All())
		}
	}
}

// R1, G1: interface down rồi up làm socket AF_PACKET báo POLLERR mãi (afpacket không xoá được lỗi của
// socket). Bản đầu thoát vòng đọc im lặng; bản R1 đọc tiếp nhưng nghỉ 100 ms giữa các lần poll suốt đời
// tiến trình nên ring nhỏ tràn (2702/6000 gói mất ở ~28 Mbps). Giờ mở lại socket: đọc lại bình thường.
func TestRecorderReopensSocketAfterLinkFlap(t *testing.T) {
	r, logs := dummyInterface(t, Config{PortMin: 40600, PortMax: 40620, RingBlockSizeKB: 128, RingBlocks: 2})
	r.Start()
	before := sendDummy(t, 10, 200)
	time.Sleep(400 * time.Millisecond)
	if got := r.Stats().Packets; got != uint64(before) {
		t.Fatalf("captured %d of %d before the link flap", got, before)
	}
	flapDummy(t)
	sent := sendDummy(t, 6000, 1200)
	time.Sleep(400 * time.Millisecond)
	r.Stop()
	// Mỗi gói hoặc được ghi hoặc được đếm là bị bỏ. Ở tốc độ này một block 128 KiB đầy sau ~36 ms nên lúc
	// vòng đọc bị lịch chậm vẫn có thể mất vài gói; bản R1 mất gần một nửa (2770/6000).
	st := r.Stats()
	if st.Packets+st.Dropped+st.KernelDropped != uint64(before+sent) || st.KernelDropped > uint64(sent/100) {
		t.Fatalf("after the link flap sent %d: %+v", sent, st)
	}
	checkReopened(t, logs)
}

// G2: interface bị xoá rồi tạo lại cùng tên (ifindex mới): socket cũ không bao giờ nhận gói nữa.
func TestRecorderReopensSocketOnRecreatedInterface(t *testing.T) {
	r, logs := dummyInterface(t, Config{PortMin: 40600, PortMax: 40620})
	r.Start()
	sendDummy(t, 10, 200)
	time.Sleep(400 * time.Millisecond)
	before := r.Stats().Packets
	ipLink(t, "link", "del", "pcapflap")
	time.Sleep(300 * time.Millisecond)
	ipLink(t, "link", "add", "pcapflap", "type", "dummy")
	ipLink(t, "addr", "add", "10.250.0.1/24", "dev", "pcapflap")
	ipLink(t, "link", "set", "pcapflap", "up")
	time.Sleep(400 * time.Millisecond)
	sendDummy(t, 10, 200)
	time.Sleep(400 * time.Millisecond)
	r.Stop()
	if before != 10 || r.Stats().Packets-before != 10 {
		t.Fatalf("captured %d before and %d after the interface was recreated, want 10 each", before, r.Stats().Packets-before)
	}
	checkReopened(t, logs)
	if len(logs.FilterMessage("pcap: cannot reopen capture socket yet").All()) == 0 {
		t.Errorf("want a warning while the interface is missing, logs %+v", logs.All())
	}
}

// G3: socket nhận mọi frame trên interface từ lúc tạo tới lúc gắn BPF: các gói đó không được ghi ra file
// (bản trước ghi 5345 gói ngoài dải cổng qua 20 lần mở khi lo đang bị gửi dồn).
func TestRecorderWritesOnlyFilteredPackets(t *testing.T) {
	const minPort, maxPort = 40600, 40620
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { // gửi dồn UDP ngoài dải lên lo
		defer close(done)
		conn, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: blastSrcPort + 5},
			&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40700})
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		b := make([]byte, 100)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = conn.Write(b)
		}
	}()
	defer func() { close(stop); <-done }()
	for i := 0; i < 10; i++ {
		dir := t.TempDir()
		r := newLoRecorder(t, Config{OutputDir: dir, PortMin: minPort, PortMax: maxPort})
		r.Start()
		time.Sleep(30 * time.Millisecond)
		r.Stop()
		for kind, off := range map[string]int{"ingress": 36, "egress": 34} {
			files, err := filepath.Glob(filepath.Join(dir, kind+"-*.pcap"))
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range files {
				for _, data := range readFrames(t, path) {
					if len(data) < off+2 {
						t.Fatalf("run %d: %s has a %d-byte frame", i, kind, len(data))
					}
					if port := int(binary.BigEndian.Uint16(data[off:])); port < minPort || port > maxPort {
						t.Fatalf("run %d: %s file has a packet for port %d outside %d-%d", i, kind, port, minPort, maxPort)
					}
				}
			}
		}
	}
}

func readFrames(t *testing.T, path string) [][]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	pr, err := pcapgo.NewReader(f)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	var frames [][]byte
	for {
		data, _, err := pr.ReadPacketData()
		if err == io.EOF {
			return frames
		}
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		frames = append(frames, data)
	}
}

// G4: gọi Stop lần nữa (đã Start hoặc chưa) không panic.
func TestRecorderStopTwice(t *testing.T) {
	for _, start := range []bool{true, false} {
		r := newLoRecorder(t, Config{PortMin: 40600, PortMax: 40620})
		if start {
			r.Start()
		}
		r.Stop()
		r.Stop()
	}
}
