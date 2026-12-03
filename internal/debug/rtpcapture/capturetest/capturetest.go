// Package capturetest ghi file pcap/pcapng nhỏ (Ethernet/IPv4/UDP) cho test đọc RTP từ capture.
// Chỉ dùng trong test.
package capturetest

import (
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"github.com/google/gopacket/pcapgo"
	"github.com/pion/rtp"
)

// Packet là một gói UDP sẽ được ghi vào capture.
type Packet struct {
	Time     time.Time
	Src, Dst string      // "ip:port", IPv4
	RTP      *rtp.Packet // payload UDP; nil thì dùng Raw
	Raw      []byte
	// Snap > 0: chỉ ghi Snap byte đầu của frame (CaptureLength < Length), giống snaplen nhỏ.
	Snap int
	// MoreFragments bật cờ IPv4 MF: gói là mảnh đầu của một datagram bị phân mảnh IP.
	MoreFragments bool
	// FragOffset > 0 (đơn vị 8 byte): mảnh sau của datagram; Raw là phần dữ liệu, không có header UDP.
	FragOffset uint16
}

// RTP tạo một gói RTP version 2.
func RTP(seq uint16, ts uint32, ssrc uint32, pt uint8, marker bool, payload []byte) *rtp.Packet {
	return &rtp.Packet{
		Header:  rtp.Header{Version: 2, PayloadType: pt, SequenceNumber: seq, Timestamp: ts, SSRC: ssrc, Marker: marker},
		Payload: payload,
	}
}

// Create tạo file cho test; file được đóng khi test kết thúc, kể cả khi test fail giữa chừng. Đóng
// bằng Close để kiểm lỗi ghi.
func Create(t testing.TB, path string) *os.File {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() }) // đã đóng thì lỗi "file already closed" bị bỏ qua
	return f
}

// Close đóng file và fail test nếu lỗi (dữ liệu chưa ghi hết xuống đĩa).
func Close(t testing.TB, f *os.File) {
	t.Helper()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// WritePCAP ghi packets ra file pcap (link type Ethernet), giống file gateway ghi.
func WritePCAP(t testing.TB, path string, packets []Packet) {
	t.Helper()
	f := Create(t, path)
	w := pcapgo.NewWriter(f)
	if err := w.WriteFileHeader(65535, layers.LinkTypeEthernet); err != nil {
		t.Fatal(err)
	}
	for _, p := range packets {
		ci, data := captured(t, p)
		if err := w.WritePacket(ci, data); err != nil {
			t.Fatal(err)
		}
	}
	Close(t, f)
}

// WritePCAPNG ghi packets ra file pcapng (một interface Ethernet).
func WritePCAPNG(t testing.TB, path string, packets []Packet) {
	t.Helper()
	f := Create(t, path)
	w, err := pcapgo.NewNgWriter(f, layers.LinkTypeEthernet)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range packets {
		ci, data := captured(t, p)
		if err := w.WritePacket(ci, data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	Close(t, f)
}

func captured(t testing.TB, p Packet) (gopacket.CaptureInfo, []byte) {
	t.Helper()
	data := frame(t, p)
	ci := gopacket.CaptureInfo{Timestamp: p.Time, CaptureLength: len(data), Length: len(data)}
	if p.Snap > 0 && p.Snap < len(data) {
		data = data[:p.Snap]
		ci.CaptureLength = p.Snap
	}
	return ci, data
}

func frame(t testing.TB, p Packet) []byte {
	t.Helper()
	srcIP, srcPort := addr(t, p.Src)
	dstIP, dstPort := addr(t, p.Dst)
	payload := p.Raw
	if p.RTP != nil {
		b, err := p.RTP.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		payload = b
	}
	eth := &layers.Ethernet{SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2},
		EthernetType: layers.EthernetTypeIPv4}
	ip := &layers.IPv4{Version: 4, IHL: 5, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: srcIP, DstIP: dstIP}
	if p.MoreFragments {
		ip.Flags = layers.IPv4MoreFragments
	}
	buf := gopacket.NewSerializeBuffer()
	opts := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	if p.FragOffset > 0 {
		ip.FragOffset = p.FragOffset
		if err := gopacket.SerializeLayers(buf, opts, eth, ip, gopacket.Payload(payload)); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	udp := &layers.UDP{SrcPort: layers.UDPPort(srcPort), DstPort: layers.UDPPort(dstPort)}
	if err := udp.SetNetworkLayerForChecksum(ip); err != nil {
		t.Fatal(err)
	}
	if err := gopacket.SerializeLayers(buf, opts, eth, ip, udp, gopacket.Payload(payload)); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func addr(t testing.TB, hostPort string) (net.IP, int) {
	t.Helper()
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		t.Fatal(err)
	}
	ip := net.ParseIP(host).To4()
	if ip == nil {
		t.Fatalf("capturetest: %q is not an IPv4 address", host)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return ip, n
}
