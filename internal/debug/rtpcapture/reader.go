// Package rtpcapture đọc file pcap/pcapng và tách các luồng RTP, dùng cho công cụ lab:
// mock-video-rtp-sender phát lại một luồng trong capture, và công cụ trích luồng video MF gửi
// sang gateway để kiểm tra đầu vào.
//
// Thuần Go (không CGO). Đọc được các link type mà gopacket v1.1.19 giải mã (Ethernet như file
// gateway ghi, Linux SLL…), kể cả pcapng nhiều interface khác link type; không đọc được Linux SLL2
// (`tcpdump -i any` bản mới): gói của nó chỉ được đếm (Capture.UnknownLink). Không ráp lại gói IP bị phân
// mảnh: mỗi datagram RTP bị phân mảnh chỉ được đếm (Capture.Fragments).
package rtpcapture

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"github.com/google/gopacket/pcapgo"
	"github.com/pion/rtp"
)

// Options điều khiển cách tách luồng.
type Options struct {
	// SplitGap > 0: trong cùng một flow (nguồn, đích, SSRC, PT), khoảng lặng dài hơn SplitGap mở
	// một luồng mới (tính từ gói bắt muộn nhất của luồng, kể cả gói nhảy xa đang chờ gói sau). MF dùng một SSRC cho mọi cuộc gọi và gateway cấp lại cổng sau 5 s, nên hai
	// cuộc gọi liên tiếp có thể trùng flow. 0: không tách.
	SplitGap time.Duration
	// Keep != nil: chỉ giữ gói (RTPPackets) của các luồng mà Keep trả true, để đọc pcap lớn mà không
	// giữ cả file trong bộ nhớ. Gọi một lần khi luồng mở (Index, Source, Destination, SSRC,
	// PayloadType, Start đã có). Thống kê của mọi luồng luôn đầy đủ. nil: giữ gói của mọi luồng.
	Keep func(s *Stream) bool
}

// Packet là một gói RTP của luồng, theo thứ tự trong capture.
type Packet struct {
	RTP  *rtp.Packet
	Time time.Time // giờ bắt gói ghi trong capture
	// Offset tính từ gói đầu của luồng; âm khi các file truyền vào chồng thời gian (Stream.TimeBackwards > 0).
	Offset time.Duration
	Seq    int64 // số thứ tự RTP đã mở rộng qua vòng 16 bit
	// Duplicate: bản ghi lại của một gói trước đó (cùng Seq, RTP timestamp và độ dài payload), như capture
	// trên lo ghi mỗi gói hai lần. Gói khác cùng Seq (sender bắt đầu lại với dãy số chồng lên) không trùng.
	Duplicate bool
	// Restart: gói đầu của dãy số bắt đầu lại (SeqStats.Restarts). Seq của nó tiếp nối Seq lớn nhất
	// trước đó, nhưng giữa hai gói có thể đã mất gói: khi ráp frame coi như có chỗ đứt.
	Restart bool
}

// SeqStats tóm tắt số thứ tự RTP của luồng.
type SeqStats struct {
	First     int64 `json:"first"`     // Seq nhỏ nhất
	Last      int64 `json:"last"`      // Seq lớn nhất
	Lost      int   `json:"lost"`      // số Seq trong [First, Last] không có trong capture
	Duplicate int   `json:"duplicate"` // bản ghi lại của cùng một gói (Packet.Duplicate)
	Reordered int   `json:"reordered"` // gói đến sau một gói có Seq lớn hơn
	// Restarts: số lần dãy số bắt đầu lại (sender khởi động lại) thay vì mất gói: seq nhảy xa (tiến
	// ≥ maxDropout hoặc lùi > maxMisorder) và gói kế tiếp nối tiếp nó (RFC 3550 A.1); Seq tiếp nối ngay
	// sau Seq lớn nhất. Gói lùi tới maxMisorder mà chiếm Seq của một gói khác (sender bắt đầu lại chồng lên
	// dãy cũ) cũng chờ gói kế tiếp như vậy. Gói nhảy lùi mà gói sau không nối tiếp là gói đến rất muộn
	// (hoặc trùng) nếu rơi vào [First, Last]; dưới First thì không thể là gói của luồng nên vẫn là bắt đầu
	// lại (gói ngay sau nó bị mất). Gói nhảy tiến không được xác nhận vẫn tính là bắt đầu lại (thường do mất
	// nhiều gói liền). Gói có giờ bắt lùi (các file chồng nhau) rơi vào [First, Last] không bao giờ là bắt đầu
	// lại; chỗ của nó dưới First (giờ bắt trong một file bị lùi, như đồng hồ chỉnh lùi) thì xử lý như gói nhảy
	// xa khác. Không nhận ra được: sender bắt đầu lại lùi tới maxMisorder đúng vào Seq của một gói đã mất, gói
	// đầu của dãy mới thành gói đến muộn và dãy mới chỉ được nhận ra từ gói thứ hai.
	Restarts int `json:"restarts"`
}

// Ngưỡng của RFC 3550 A.1 để phân biệt mất/đến muộn với dãy số bắt đầu lại.
const (
	maxDropout  = 3000
	maxMisorder = 100
)

// Stream là một luồng RTP: một flow, hoặc một đoạn của flow khi tách theo khoảng lặng.
// Tám khoá JSON đầu giữ nguyên định dạng --inspect của mock-video-rtp-sender (E2E đọc chúng).
type Stream struct {
	Index int `json:"index"`
	// Source, Destination: "địa chỉ:cổng"; địa chỉ IPv6 trong ngoặc vuông ("[2001:db8::1]:5004").
	Source      string    `json:"source"`
	Destination string    `json:"destination"`
	SSRC        uint32    `json:"ssrc"`
	PayloadType uint8     `json:"payload_type"`
	Duration    float64   `json:"duration_sec"`
	Packets     int       `json:"packets"`  // số gói trong capture, kể cả gói trùng
	Frames      int       `json:"frames"`   // số gói có marker, không tính gói trùng
	Pictures    int       `json:"pictures"` // số gói mở picture (StartsPicture), không tính gói trùng; 0 nếu luồng không có SPS và PPS
	Start       time.Time `json:"start"`
	End         time.Time `json:"end"`
	// SPS, PPS: có SPS/PPS trong RTP (gói đơn hoặc STAP-A). Chỉ tính với payload type động (96–127) và
	// header NAL hợp lệ (forbidden bit 0, nal_ref_idc ≠ 0; header STAP-A chỉ kiểm forbidden bit), SPS phải
	// có profile_idc H.264: luồng audio (PCMU, DTMF) có byte đầu type 7/8 không bị coi là video.
	SPS bool     `json:"sps"`
	PPS bool     `json:"pps"`
	Seq SeqStats `json:"seq"`
	// TimeBackwards: số gói có giờ bắt sớm hơn gói trước của luồng (các file truyền vào chồng thời gian,
	// hoặc pcapng nhiều interface). Gói vẫn giữ thứ tự trong capture; End là giờ bắt muộn nhất.
	TimeBackwards int `json:"time_backwards"`

	packets []Packet
	keep    bool
	seen    map[int64]copyKey // gói đầu của mỗi Seq; chỉ dùng khi đọc
	maxRaw  uint16            // seq 16 bit của gói có Seq.Last
	pending jump              // gói nhảy xa chờ gói kế tiếp xác nhận dãy số bắt đầu lại
}

// copyKey nhận ra bản ghi lại của cùng một gói: capture trên lo ghi hai bản giống hệt nhau.
type copyKey struct {
	timestamp uint32
	size      int
}

// jump là gói có seq nhảy xa (kèm các bản ghi lại của nó), chưa biết là dãy số bắt đầu lại hay gói lạc.
type jump []arrival

type arrival struct {
	p  *rtp.Packet
	at time.Time
}

// RTPPackets trả các gói của luồng theo thứ tự trong capture (kể cả gói trùng); rỗng nếu
// Options.Keep không giữ luồng này.
func (s *Stream) RTPPackets() []Packet { return s.packets }

// Capture là kết quả đọc một hoặc nhiều file.
type Capture struct {
	Streams   []*Stream // theo thứ tự gói đầu tiên; Index = vị trí
	Truncated int       // gói RTP (hoặc UDP bị cắt trước hết header RTP) bị cắt ngắn theo snaplen, đã bỏ qua; frame khác bị cắt không tính
	Fragments int       // gói UDP bị phân mảnh IP, đã bỏ qua
	// Incomplete: số file kết thúc bằng bản ghi chưa ghi xong (gateway đang ghi, hoặc bị dừng giữa chừng);
	// bản ghi đó bị bỏ, các gói trước nó vẫn đọc được. pcap không nén: phát hiện cả file dừng ngay sau header
	// của bản ghi; pcapng: block cuối thiếu (kể cả chỉ thiếu trailer); pcap nén gzip: chỉ khi bản ghi bị cắt
	// giữa chừng. Tính cả file ngắn hơn header file (vừa tạo, hoặc ghi header lỗi khi đầy đĩa): file đó bị
	// bỏ qua.
	Incomplete int
	// UnknownLink: số gói có tầng liên kết không giải mã được (link type gopacket không hỗ trợ, như Linux SLL2
	// của `tcpdump -i any` bản mới), đã bỏ qua: bắt lại bằng `tcpdump -i <interface>`. Frame giải mã được mà
	// không mang IP (ARP, LLDP…) không tính.
	UnknownLink int
}

type flowKey struct {
	src, dst string
	ssrc     uint32
	pt       uint8
}

type packetReader interface {
	ReadPacketData() ([]byte, gopacket.CaptureInfo, error)
	LinkType() layers.LinkType
}

// captureFile là một file capture đang mở.
type captureFile struct {
	packetReader
	file *os.File
	// pcap: pcap không nén. Bản ghi nối tiếp nhau (header 16 byte + dữ liệu) sau header file 24 byte, nên
	// biết được vị trí kết thúc của bản ghi cuối đã đọc.
	pcap bool
	ng   bool // pcapng
}

// errShortCapture: file capture ngắn hơn header file của nó.
var errShortCapture = errors.New("file shorter than its capture header")

const pcapFileHeader, pcapRecordHeader = 24, 16

// maxSnaplen: độ dài bản ghi pcap lớn nhất được đọc (giới hạn của libpcap/tcpdump).
const maxSnaplen = 262144

// unreadBytes cho biết file còn byte sau offset (vị trí sau bản ghi cuối đã đọc), đo lúc gọi.
func (f captureFile) unreadBytes(offset int64) bool {
	info, err := f.file.Stat()
	return err == nil && info.Size() > offset
}

// endsOnBlock cho biết file pcapng kết thúc đúng ở cuối một block: 4 byte cuối (độ dài block, lặp lại ở
// trailer) bằng độ dài ghi ở header của chính block đó. NgReader trả io.EOF cả khi block cuối bị cắt.
func (f captureFile) endsOnBlock() bool {
	info, err := f.file.Stat()
	if err != nil {
		return true // không kiểm được: không báo
	}
	size := info.Size()
	var b [12]byte
	if size < 12 {
		return false
	}
	if _, err := f.file.ReadAt(b[:], 0); err != nil {
		return true
	}
	var order binary.ByteOrder = binary.BigEndian
	if binary.LittleEndian.Uint32(b[8:]) == 0x1a2b3c4d { // byte-order magic của section header
		order = binary.LittleEndian
	}
	if _, err := f.file.ReadAt(b[:4], size-4); err != nil {
		return true
	}
	n := int64(order.Uint32(b[:4]))
	if n < 12 || n%4 != 0 || n > size {
		return false
	}
	if _, err := f.file.ReadAt(b[:4], size-n+4); err != nil {
		return true
	}
	return int64(order.Uint32(b[:4])) == n
}

var ngMagic = []byte{0x0a, 0x0d, 0x0d, 0x0a}

func isPcapMagic(magic []byte) bool {
	switch binary.LittleEndian.Uint32(magic) {
	case 0xa1b2c3d4, 0xd4c3b2a1, 0xa1b23c4d, 0x4d3cb2a1:
		return true
	}
	return false
}

func isGzip(magic []byte) bool { return magic[0] == 0x1f && magic[1] == 0x8b }

// IsCapture cho biết path có phải file pcap/pcapng, hoặc pcap nén gzip (Read đọc được), theo magic bytes.
// path rỗng: false.
func IsCapture(path string) (bool, error) {
	if path == "" {
		return false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var magic [4]byte
	if _, err = io.ReadFull(f, magic[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil // ngắn hơn magic: không phải capture
		}
		return false, err
	}
	if isGzip(magic[:]) { // pcapgo chỉ giải nén pcap, không giải nén pcapng
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return false, err
		}
		z, err := gzip.NewReader(f)
		if err != nil {
			return false, nil
		}
		defer z.Close()
		if _, err := io.ReadFull(z, magic[:]); err != nil {
			return false, nil
		}
		return isPcapMagic(magic[:]), nil
	}
	return isPcapMagic(magic[:]) || bytes.Equal(magic[:], ngMagic), nil
}

// Read đọc các file capture (pcap hoặc pcapng) theo thứ tự gói đầu tiên của từng file, nên
// các file gateway chia nhỏ (ingress-…-0001, -0002) được nối lại dù truyền theo thứ tự nào. Một
// file truyền nhiều lần (kể cả qua tên khác) chỉ được đọc một lần.
//
// Các file được đọc lần lượt, không trộn gói theo giờ bắt, nên không hỗ trợ các file chồng thời gian nhau
// (bản sao của file, file của pod khác, tcpdump cùng lúc với file gateway): chồng nhau từ 62538 gói
// (65536 − maxDropout + 2) trở lên thì gói trùng không được nhận ra, và với SplitGap gói của cuộc gọi cũ ở file
// sau bị gắn vào luồng mới nhất của flow. Các file gateway xoay vòng không bao giờ chồng nhau.
func Read(paths []string, opt Options) (*Capture, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("rtpcapture: no capture files")
	}
	unique, err := uniqueFiles(paths)
	if err != nil {
		return nil, err
	}
	ordered, short, err := byFirstPacket(unique)
	if err != nil {
		return nil, err
	}
	c := &Capture{Incomplete: short}
	flows := make(map[flowKey]*Stream)
	for _, path := range ordered {
		if err := c.readFile(path, opt, flows); err != nil {
			return nil, err
		}
	}
	for _, s := range c.Streams {
		s.finish()
	}
	return c, nil
}

// H264Streams trả bản sao các luồng có SPS và PPS trong RTP và ít nhất một frame (gói marker, hoặc
// picture với nguồn không bật marker), Index đánh lại từ 0 theo danh sách mới. Gói cũng được sao chép:
// sửa bản sao không đổi luồng gốc.
func H264Streams(streams []*Stream) []*Stream {
	var out []*Stream
	for _, s := range streams {
		if s.SPS && s.PPS && (s.Frames > 0 || s.Pictures > 0) {
			cp := *s
			cp.Index = len(out)
			cp.packets = make([]Packet, len(s.packets))
			for i, p := range s.packets {
				p.RTP = p.RTP.Clone()
				cp.packets[i] = p
			}
			out = append(out, &cp)
		}
	}
	return out
}

func uniqueFiles(paths []string) ([]string, error) {
	var out []string
	var seen []os.FileInfo
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		dup := false
		for _, s := range seen {
			dup = dup || os.SameFile(s, info)
		}
		if !dup {
			out = append(out, path)
			seen = append(seen, info)
		}
	}
	return out, nil
}

func open(path string) (captureFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return captureFile{}, err
	}
	buffer := bufio.NewReader(f)
	magic, err := buffer.Peek(4)
	if err != nil {
		f.Close()
		if err == io.EOF {
			err = errShortCapture // ngắn hơn magic: file rỗng hoặc vừa tạo
		}
		return captureFile{}, fmt.Errorf("%s: %w", path, err)
	}
	c := captureFile{file: f, ng: bytes.Equal(magic, ngMagic)}
	if c.ng {
		// Mỗi gói mang link type của interface ghi ra nó (CaptureInfo.AncillaryData[0]).
		c.packetReader, err = pcapgo.NewNgReader(buffer, pcapgo.NgReaderOptions{WantMixedLinkType: true})
	} else {
		c.pcap = !isGzip(magic)
		var r *pcapgo.Reader
		if r, err = pcapgo.NewReader(buffer); err == nil {
			// Có bộ ghi không cắt gói theo snaplen ghi trong header (Python dpkt mặc định 1500); tcpdump và
			// Wireshark bỏ qua giá trị đó. Bản ghi dài hơn maxSnaplen vẫn là lỗi (file hỏng).
			r.SetSnaplen(max(r.Snaplen(), maxSnaplen))
			c.packetReader = r
		}
	}
	if err != nil {
		f.Close()
		// Header file chưa ghi xong; file không phải capture (magic khác) vẫn là lỗi.
		if (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) && (c.ng || isPcapMagic(magic) || isGzip(magic)) {
			err = errShortCapture
		}
		return captureFile{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// byFirstPacket sắp các file theo giờ bắt gói đầu tiên; short là số file ngắn hơn header file, bị bỏ.
func byFirstPacket(paths []string) (ordered []string, short int, err error) {
	type file struct {
		path  string
		first time.Time
	}
	files := make([]file, 0, len(paths))
	for _, path := range paths {
		f, err := open(path)
		if errors.Is(err, errShortCapture) {
			short++
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		_, ci, err := f.ReadPacketData()
		f.file.Close()
		if err != nil && err != io.EOF && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, 0, fmt.Errorf("%s: read capture: %w", path, err)
		}
		files = append(files, file{path: path, first: ci.Timestamp})
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].first.Before(files[j].first) })
	ordered = make([]string, len(files))
	for i, f := range files {
		ordered[i] = f.path
	}
	return ordered, short, nil
}

func (c *Capture) readFile(path string, opt Options, flows map[flowKey]*Stream) error {
	r, err := open(path)
	if err != nil {
		return err
	}
	defer r.file.Close()
	offset := int64(pcapFileHeader) // pcap: vị trí sau bản ghi cuối đã đọc
	for {
		data, info, err := r.ReadPacketData()
		if err == io.EOF {
			// pcapgo trả io.EOF cả khi file pcap dừng ngay sau header của bản ghi (chưa có byte dữ liệu nào),
			// và khi block cuối của pcapng bị cắt.
			if r.pcap && r.unreadBytes(offset) || r.ng && !r.endsOnBlock() {
				c.Incomplete++
			}
			return nil
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			c.Incomplete++ // bản ghi cuối chưa ghi xong: gateway đang ghi, hoặc bị dừng giữa chừng
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: read capture: %w", path, err)
		}
		offset += pcapRecordHeader + int64(len(data))
		linkType := r.LinkType()
		if len(info.AncillaryData) > 0 {
			if lt, ok := info.AncillaryData[0].(layers.LinkType); ok {
				linkType = lt
			}
		}
		packet := gopacket.NewPacket(data, linkType, gopacket.DecodeOptions{Lazy: true, NoCopy: true})
		network := packet.NetworkLayer()
		if network == nil {
			if l := packet.Layers(); len(l) > 0 && l[0].LayerType() == gopacket.LayerTypeDecodeFailure {
				c.UnknownLink++ // tầng liên kết không giải mã được: link type gopacket không hỗ trợ
			}
			continue
		}
		// gopacket không giải mã UDP của gói bị phân mảnh; đếm để báo cáo thay vì bỏ im lặng.
		if fragment, rtpDatagram := fragmentInfo(packet, network); fragment {
			if rtpDatagram {
				c.Fragments++
			}
			continue
		}
		udp, ok := packet.Layer(layers.LayerTypeUDP).(*layers.UDP)
		if !ok {
			continue
		}
		if info.CaptureLength < info.Length {
			// Gói RTP bị cắt theo snaplen không dùng được; bị cắt trước hết header RTP thì không biết có
			// phải RTP không nên cũng tính.
			if len(udp.Payload) < 12 || looksLikeRTP(udp.Payload) {
				c.Truncated++
			}
			continue
		}
		p, ok := parseRTP(udp.Payload)
		if !ok {
			continue
		}
		key := flowKey{
			src:  net.JoinHostPort(network.NetworkFlow().Src().String(), strconv.Itoa(int(udp.SrcPort))),
			dst:  net.JoinHostPort(network.NetworkFlow().Dst().String(), strconv.Itoa(int(udp.DstPort))),
			ssrc: p.SSRC, pt: p.PayloadType,
		}
		s := flows[key]
		if s == nil || opt.SplitGap > 0 && info.Timestamp.Sub(s.lastCaptured()) > opt.SplitGap {
			s = &Stream{Index: len(c.Streams), Source: key.src, Destination: key.dst, SSRC: key.ssrc, PayloadType: key.pt,
				Start: info.Timestamp, seen: make(map[int64]copyKey)}
			s.keep = opt.Keep == nil || opt.Keep(s)
			flows[key] = s
			c.Streams = append(c.Streams, s)
		}
		s.add(p, info.Timestamp)
	}
}

// fragmentInfo: fragment = gói là một mảnh IP (v4 hoặc v6); rtpDatagram = đó là mảnh đầu (offset 0)
// của một datagram UDP mang RTP. Mỗi datagram chỉ có một mảnh đầu nên chỉ được đếm một lần.
func fragmentInfo(packet gopacket.Packet, network gopacket.NetworkLayer) (fragment, rtpDatagram bool) {
	switch ip := network.(type) {
	case *layers.IPv4:
		if ip.Flags&layers.IPv4MoreFragments == 0 && ip.FragOffset == 0 {
			return false, false
		}
		return true, ip.Protocol == layers.IPProtocolUDP && ip.FragOffset == 0 && udpCarriesRTP(ip.Payload)
	case *layers.IPv6:
		frag, ok := packet.Layer(layers.LayerTypeIPv6Fragment).(*layers.IPv6Fragment)
		if !ok {
			return false, false
		}
		return true, frag.NextHeader == layers.IPProtocolUDP && frag.FragmentOffset == 0 && udpCarriesRTP(frag.Payload)
	}
	return false, false
}

// udpCarriesRTP: b bắt đầu bằng header UDP (8 byte) và phần sau trông như header RTP.
func udpCarriesRTP(b []byte) bool {
	return len(b) >= 8 && looksLikeRTP(b[8:])
}

// looksLikeRTP: đủ header cố định 12 byte, version 2, không phải RTCP (packet type 192..223, cùng bit version).
func looksLikeRTP(b []byte) bool {
	return len(b) >= 12 && b[0]>>6 == 2 && (b[1] < 192 || b[1] > 223)
}

// parseRTP nhận cả gói không có payload (chỉ padding, keepalive): chúng vẫn chiếm một seq.
func parseRTP(payload []byte) (*rtp.Packet, bool) {
	if !looksLikeRTP(payload) {
		return nil, false
	}
	p := &rtp.Packet{}
	if err := p.Unmarshal(payload); err != nil {
		return nil, false
	}
	return p.Clone(), true
}

// add nhận gói kế tiếp của luồng theo thứ tự trong capture và mở rộng seq 16 bit theo Seq lớn nhất
// đã thấy (RFC 3550 A.1): tiến dưới maxDropout là bình thường (kể cả quay vòng), lùi tới maxMisorder
// là gói đến muộn/trùng. Gói nhảy xa hơn chờ gói kế tiếp: nối tiếp nó thì dãy số bắt đầu lại. Gói cùng
// seq với gói đang chờ (bản ghi lại trên lo) chờ cùng nó.
func (s *Stream) add(p *rtp.Packet, at time.Time) {
	if j := s.pending; j != nil {
		if p.SequenceNumber == j[0].p.SequenceNumber {
			s.pending = append(j, arrival{p, at})
			return
		}
		s.pending = nil
		if p.SequenceNumber == j[0].p.SequenceNumber+1 {
			s.placeJump(j, s.Seq.Last+1, true)
		} else {
			s.placeUnconfirmed(j)
		}
	}
	if s.Packets == 0 {
		s.place(p, at, int64(p.SequenceNumber), false)
		return
	}
	delta := p.SequenceNumber - s.maxRaw
	behind := s.Seq.Last - int64(1<<16-int(delta)) // Seq của gói nếu nó ở phía sau Seq lớn nhất
	switch {
	case delta < maxDropout:
		s.place(p, at, s.Seq.Last+int64(delta), false)
	case delta >= 1<<16-maxMisorder:
		// Seq đã có gói khác: có thể sender bắt đầu lại, gói sau xác nhận. Gói có giờ bắt lùi (file chồng
		// nhau) thì không bao giờ là bắt đầu lại.
		if first, ok := s.seen[behind]; ok && first != (copyKey{p.Timestamp, len(p.Payload)}) && !at.Before(s.End) {
			s.pending = jump{{p, at}}
			return
		}
		s.place(p, at, behind, false)
	case at.Before(s.End) && behind >= s.Seq.First:
		// Giờ bắt lùi (các file chồng nhau): gói đã ghi ở file khác, không phải dãy số mới; nó ở phía sau
		// Seq lớn nhất, có thể xa hơn nửa vòng seq khi các file chồng nhau nhiều. Chỗ đó dưới First thì không
		// thể là gói đã ghi (giờ bắt trong một file bị lùi): xử lý như gói nhảy xa khác.
		s.place(p, at, behind, false)
	default:
		s.pending = jump{{p, at}}
	}
}

// placeUnconfirmed xếp gói nhảy xa mà gói kế tiếp không nối tiếp: nhảy lùi vào [First, Last] là gói đến
// rất muộn (hoặc trùng); nhảy tiến, hoặc lùi xuống dưới First, vẫn coi là bắt đầu lại để không tính hàng
// nghìn gói mất.
func (s *Stream) placeUnconfirmed(j jump) {
	if d := int16(j[0].p.SequenceNumber - s.maxRaw); d < 0 && s.Seq.Last+int64(d) >= s.Seq.First {
		s.placeJump(j, s.Seq.Last+int64(d), false)
	} else {
		s.placeJump(j, s.Seq.Last+1, true)
	}
}

// placeJump xếp gói nhảy xa và các bản ghi lại của nó vào cùng Seq.
func (s *Stream) placeJump(j jump, seq int64, restart bool) {
	for i, a := range j {
		s.place(a.p, a.at, seq, restart && i == 0)
	}
}

// lastCaptured trả giờ bắt muộn nhất của luồng, kể cả gói nhảy xa đang chờ gói sau.
func (s *Stream) lastCaptured() time.Time {
	last := s.End
	for _, a := range s.pending {
		if a.at.After(last) {
			last = a.at
		}
	}
	return last
}

// finish xếp gói nhảy xa còn chờ khi capture hết.
func (s *Stream) finish() {
	if j := s.pending; j != nil {
		s.pending = nil
		s.placeUnconfirmed(j)
	}
	s.seen = nil
	if !s.SPS || !s.PPS {
		s.Pictures = 0 // gói audio/DTMF có thể trông như slice đầu picture
	}
}

func (s *Stream) place(p *rtp.Packet, at time.Time, seq int64, restart bool) {
	if restart {
		s.Seq.Restarts++
	}
	if s.Packets == 0 {
		s.Seq.First, s.Seq.Last = seq, seq
	}
	if seq >= s.Seq.Last {
		s.maxRaw = p.SequenceNumber
	}
	pkt := Packet{RTP: p, Time: at, Offset: at.Sub(s.Start), Seq: seq, Restart: restart}
	key := copyKey{p.Timestamp, len(p.Payload)}
	if first, ok := s.seen[seq]; ok && first == key {
		pkt.Duplicate = true
		s.Seq.Duplicate++
	} else {
		if len(s.seen) > 0 && seq < s.Seq.Last {
			s.Seq.Reordered++
		}
		if !ok {
			s.seen[seq] = key
		}
		s.Seq.First = min(s.Seq.First, seq)
		s.Seq.Last = max(s.Seq.Last, seq)
		if p.Marker && len(p.Payload) > 0 {
			s.Frames++
		}
		if p.PayloadType >= 96 && p.PayloadType <= 127 && StartsPicture(p.Payload) {
			s.Pictures++
		}
		s.noteParameterSets(p)
	}
	if s.keep {
		s.packets = append(s.packets, pkt)
	}
	if s.Packets > 0 && at.Before(s.End) {
		s.TimeBackwards++
	} else {
		s.End = at
	}
	s.Packets++
	s.Duration = s.End.Sub(s.Start).Seconds()
	s.Seq.Lost = int(s.Seq.Last-s.Seq.First+1) - len(s.seen)
}

// noteParameterSets ghi nhận SPS/PPS trong gói (xem Stream.SPS). H.264 qua RTP luôn dùng payload type
// động.
func (s *Stream) noteParameterSets(p *rtp.Packet) {
	payload := p.Payload
	if p.PayloadType < 96 || p.PayloadType > 127 || len(payload) == 0 || payload[0]&0x80 != 0 {
		return
	}
	if payload[0]&31 != 24 {
		s.noteNAL(payload)
		return
	}
	// STAP-A: header chỉ kiểm forbidden bit, vì MF gửi STAP-A có nal_ref_idc = 0 (0x18) dù chứa SPS/PPS.
	for rest := payload[1:]; len(rest) >= 2; {
		size := int(binary.BigEndian.Uint16(rest))
		rest = rest[2:]
		if size == 0 || size > len(rest) {
			return
		}
		s.noteNAL(rest[:size])
		rest = rest[size:]
	}
}

// StartsPicture: payload RTP H.264 (RFC 6184) mở một picture, tức chứa slice (type 1, 2, 5) có
// first_mb_in_slice = 0 (bit đầu sau header NAL là 1), dạng gói đơn, mảnh FU-A đầu hoặc trong STAP-A.
// Dùng để đếm frame của nguồn không bật marker. Không nhận ra ASO (slice của một picture đến không theo
// thứ tự) và redundant picture; video xen kẽ gửi theo field (PAFF) tính mỗi field một picture.
func StartsPicture(payload []byte) bool {
	if len(payload) < 2 || payload[0]&0x80 != 0 {
		return false
	}
	switch payload[0] & 31 {
	case 24: // STAP-A
		for rest := payload[1:]; len(rest) >= 2; {
			size := int(binary.BigEndian.Uint16(rest))
			rest = rest[2:]
			if size == 0 || size > len(rest) {
				return false
			}
			if firstSliceNAL(rest[:size]) {
				return true
			}
			rest = rest[size:]
		}
		return false
	case 28: // FU-A: mảnh đầu (S) của slice, byte sau FU header là đầu slice header
		return len(payload) >= 3 && payload[1]&0x80 != 0 && sliceType(payload[1]&31) && payload[2]&0x80 != 0
	default:
		return firstSliceNAL(payload)
	}
}

// firstSliceNAL: nal là slice có first_mb_in_slice = 0. Slice của picture không làm tham chiếu có
// nal_ref_idc = 0 nên chỉ kiểm forbidden bit.
func firstSliceNAL(nal []byte) bool {
	return len(nal) >= 2 && nal[0]&0x80 == 0 && sliceType(nal[0]&31) && nal[1]&0x80 != 0
}

// sliceType: NAL chứa slice header (slice không phân vùng, phân vùng A, slice IDR).
func sliceType(t byte) bool { return t == 1 || t == 2 || t == 5 }

// noteNAL ghi nhận nal nếu là SPS (profile H.264 hợp lệ) hoặc PPS. SPS/PPS luôn có nal_ref_idc ≠ 0.
func (s *Stream) noteNAL(nal []byte) {
	if !validNALHeader(nal) {
		return
	}
	switch nal[0] & 31 {
	case 7:
		s.SPS = s.SPS || len(nal) > 1 && h264Profiles[nal[1]]
	case 8:
		s.PPS = true
	}
}

// validNALHeader: b bắt đầu bằng header NAL có forbidden_zero_bit = 0 và nal_ref_idc ≠ 0.
func validNALHeader(b []byte) bool {
	return len(b) > 0 && b[0]&0x80 == 0 && b[0]&0x60 != 0
}

// h264Profiles là các profile_idc của H.264 (ITU-T H.264 phụ lục A, G, H, I).
var h264Profiles = map[byte]bool{
	44: true, 66: true, 77: true, 83: true, 86: true, 88: true, 100: true, 110: true, 118: true, 122: true,
	128: true, 134: true, 135: true, 138: true, 139: true, 244: true,
}
