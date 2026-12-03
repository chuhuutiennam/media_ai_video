//go:build linux

package pcap

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/afpacket"
	"go.uber.org/zap"
	"golang.org/x/net/bpf"
)

// Recorder captures RTP packets via two AF_PACKET sockets — one per direction —
// and writes them to separate PCAP files via dedicated writer goroutines.
//
// Ingress socket: BPF filter "udp dst portrange PortMin-PortMax"
//
//	→ packets arriving from MF into the gateway's port pool.
//
// Egress socket:  BPF filter "udp src portrange PortMin-PortMax"
//
//	→ packets sent by the gateway back to MF (paced TTS audio).
//
// Both capture loops and both writers run independently; if either queue fills,
// PCAP packets are dropped (drop counter incremented) without affecting the
// RTP data plane. Packets the kernel drops because the ring is full are read
// from PACKET_STATISTICS (KernelDropped) and logged as a warning while capturing.
type Recorder struct {
	cfg Config

	// Sockets opened by New; Start hands them to the capture loops, which own and close them.
	ingressTP *afpacket.TPacket
	egressTP  *afpacket.TPacket
	// Filters, attached again when a capture loop reopens its socket.
	ingressBPF []bpf.RawInstruction
	egressBPF  []bpf.RawInstruction

	ingressQ chan capturedPacket
	egressQ  chan capturedPacket

	stopCh    chan struct{}
	stopOnce  sync.Once
	captureWG sync.WaitGroup
	writerWG  sync.WaitGroup

	statsEvery time.Duration // how often capture loops read kernel drop counters; 0 → 10 s

	packets       atomic.Uint64
	bytes         atomic.Uint64
	dropped       atomic.Uint64
	writeErrs     atomic.Uint64
	kernelDropped atomic.Uint64
	ringFreezes   atomic.Uint64
}

// New creates a Recorder. Call Start() to begin capture.
// Returns an error if AF_PACKET sockets cannot be created (e.g. missing CAP_NET_RAW).
func New(cfg Config) (*Recorder, error) {
	if cfg.PortMin == 0 || cfg.PortMax == 0 || cfg.PortMin > cfg.PortMax {
		return nil, fmt.Errorf("pcap: invalid port range %d-%d", cfg.PortMin, cfg.PortMax)
	}
	if cfg.Interface == "" {
		return nil, fmt.Errorf("pcap: interface must be specified")
	}
	if err := cfg.ValidateRing(); err != nil {
		return nil, fmt.Errorf("pcap: %w", err)
	}

	ingressBPF := udpDstPortRangeBPF(cfg.PortMin, cfg.PortMax)
	ingressTP, err := openSocket(cfg, ingressBPF)
	if err != nil {
		return nil, fmt.Errorf("pcap: ingress socket: %w", err)
	}
	egressBPF := udpSrcPortRangeBPF(cfg.PortMin, cfg.PortMax)
	egressTP, err := openSocket(cfg, egressBPF)
	if err != nil {
		ingressTP.Close()
		return nil, fmt.Errorf("pcap: egress socket: %w", err)
	}

	qs := cfg.queueSize()
	return &Recorder{
		cfg:        cfg,
		ingressTP:  ingressTP,
		egressTP:   egressTP,
		ingressBPF: ingressBPF,
		egressBPF:  egressBPF,
		ingressQ:   make(chan capturedPacket, qs),
		egressQ:    make(chan capturedPacket, qs),
		stopCh:     make(chan struct{}),
	}, nil
}

// Start launches 4 goroutines: ingress capture, egress capture, ingress writer,
// egress writer. Non-blocking — returns immediately.
func (r *Recorder) Start() {
	iw := newPcapWriter(r.cfg, "ingress", r.ingressQ, &r.packets, &r.bytes, &r.writeErrs)
	ew := newPcapWriter(r.cfg, "egress", r.egressQ, &r.packets, &r.bytes, &r.writeErrs)

	ingressTP, egressTP := r.ingressTP, r.egressTP
	r.ingressTP, r.egressTP = nil, nil // owned by the capture loops from here on
	r.captureWG.Add(2)
	go func() { defer r.captureWG.Done(); r.captureLoop(ingressTP, r.ingressBPF, r.ingressQ, "ingress") }()
	go func() { defer r.captureWG.Done(); r.captureLoop(egressTP, r.egressBPF, r.egressQ, "egress") }()
	r.writerWG.Add(2)
	go func() { defer r.writerWG.Done(); iw.Run() }()
	go func() { defer r.writerWG.Done(); ew.Run() }()

	zap.L().Info("pcap: capture started",
		zap.String("interface", r.cfg.Interface),
		zap.Uint16("port_min", r.cfg.PortMin),
		zap.Uint16("port_max", r.cfg.PortMax),
		zap.String("output_dir", r.cfg.OutputDir),
		zap.Int("ring_block_size_kb", r.cfg.ringBlockSize()>>10),
		zap.Int("ring_blocks", r.cfg.ringBlocks()),
	)
}

// Stop signals all goroutines to exit, waits for them and logs the final counters. Calling it again
// does nothing.
//
// The capture loops read straight from the mmap'd rings, so each loop closes its own socket when it
// exits: closing a socket under a running read unmaps the ring and crashes the process ("unexpected
// fault address"). A loop notices stopCh within one poll timeout (100 ms).
func (r *Recorder) Stop() { r.stopOnce.Do(r.stop) }

func (r *Recorder) stop() {
	close(r.stopCh)
	r.captureWG.Wait() // loops read the final kernel counters, close their sockets and queues on exit
	if r.ingressTP != nil { // never started: no loop owns the sockets
		r.ingressTP.Close()
		r.egressTP.Close()
	}
	r.writerWG.Wait() // writers drain the closed queues
	st := r.Stats()
	zap.L().Info("pcap: capture stopped",
		zap.Uint64("packets", st.Packets),
		zap.Uint64("bytes", st.Bytes),
		zap.Uint64("dropped", st.Dropped),
		zap.Uint64("write_errors", st.WriteErrs),
		zap.Uint64("kernel_dropped", st.KernelDropped),
		zap.Uint64("ring_freezes", st.RingFreezes),
	)
}

// Stats returns a snapshot of capture counters. Kernel counters are refreshed by the capture
// loops every statsEvery and when they exit.
func (r *Recorder) Stats() Stats {
	return Stats{
		Packets:       r.packets.Load(),
		Bytes:         r.bytes.Load(),
		Dropped:       r.dropped.Load(),
		WriteErrs:     r.writeErrs.Load(),
		KernelDropped: r.kernelDropped.Load(),
		RingFreezes:   r.ringFreezes.Load(),
	}
}

// kernelCounters holds one socket's PACKET_STATISTICS totals already added to the recorder.
type kernelCounters struct {
	direction      string
	drops, freezes uint32 // the kernel counters are 32-bit; deltas are taken modulo 2^32
}

// readKernelStats adds the socket's new kernel drops and ring freezes to the recorder counters
// and, when warn is set, logs a warning if the kernel dropped packets since the last read.
func (r *Recorder) readKernelStats(tp *afpacket.TPacket, k *kernelCounters, warn bool) {
	v1, v3, err := tp.SocketStats()
	if err != nil {
		zap.L().Debug("pcap: socket stats", zap.String("direction", k.direction), zap.Error(err))
		return
	}
	// Only the counters of the TPACKET version in use are non-zero.
	drops := uint32(v1.Drops()) + uint32(v3.Drops())
	freezes := uint32(v3.QueueFreezes())
	newDrops := drops - k.drops
	r.kernelDropped.Add(uint64(newDrops))
	r.ringFreezes.Add(uint64(freezes - k.freezes))
	k.drops, k.freezes = drops, freezes
	if warn && newDrops > 0 {
		zap.L().Warn("pcap: packets dropped",
			zap.String("direction", k.direction),
			zap.Uint32("kernel_dropped", newDrops),
			zap.Uint32("kernel_dropped_total", drops),
			zap.Uint32("ring_freezes_total", freezes),
			zap.Int("ring_block_size_kb", r.cfg.ringBlockSize()>>10),
			zap.Int("ring_blocks", r.cfg.ringBlocks()),
		)
	}
}

func (r *Recorder) statsInterval() time.Duration {
	if r.statsEvery <= 0 {
		return 10 * time.Second
	}
	return r.statsEvery
}

// pollErrorPause is how often a capture loop whose socket failed checks whether it can reopen it.
const pollErrorPause = 100 * time.Millisecond

// captureLoop reads packets from tp, which it owns, and enqueues them; on POLLERR it replaces tp (see
// reopen). It exits when stopCh is closed or a read fails otherwise, then reads the final kernel
// counters, closes its socket and closes q so the corresponding writer exits.
func (r *Recorder) captureLoop(tp *afpacket.TPacket, filter []bpf.RawInstruction, q chan<- capturedPacket, direction string) {
	defer close(q)
	k := kernelCounters{direction: direction}
	defer func() {
		if tp != nil { // nil: Stop came while reopening, the failed socket is already closed
			r.readKernelStats(tp, &k, false)
			tp.Close()
		}
	}()
	every := r.statsInterval()
	next := time.Now().Add(every)
	snapLen := int(r.cfg.snapLen())
	for {
		select {
		case <-r.stopCh:
			return
		default:
		}
		if now := time.Now(); !now.Before(next) {
			r.readKernelStats(tp, &k, true)
			next = now.Add(every)
		}

		data, ci, err := tp.ZeroCopyReadPacketData()
		if err != nil {
			switch err {
			case afpacket.ErrTimeout:
				continue
			case afpacket.ErrPoll:
				if tp = r.reopen(tp, filter, &k); tp == nil {
					return
				}
				continue
			default:
				zap.L().Warn("pcap: capture read failed, stopping this direction",
					zap.String("direction", direction), zap.Error(err))
				return
			}
		}

		// ZeroCopyReadPacketData returns a slice into the ring buffer that is
		// valid only until the next call. Copy before enqueuing.
		n := len(data)
		if n > snapLen {
			n = snapLen
		}
		cp := make([]byte, n)
		copy(cp, data[:n])

		pkt := capturedPacket{
			ci: gopacket.CaptureInfo{
				Timestamp:     ci.Timestamp,
				CaptureLength: n,
				Length:        ci.Length,
			},
			data: cp,
		}
		select {
		case q <- pkt:
		default:
			r.dropped.Add(1)
		}
	}
}

// reopen replaces a socket that reports POLLERR and returns the new one, or nil if Stop is called
// first. POLLERR means the interface went down (maybe up again by now) or was removed: afpacket cannot
// clear the socket error, so every later poll fails at once, and a socket bound to a removed interface
// never receives again. reopen closes the socket and every pollErrorPause checks whether the interface
// exists and is up, then opens a new socket with the same filter. Packets in the old ring's unfinished
// block, and those arriving until the new socket is open and drained, are not captured.
func (r *Recorder) reopen(tp *afpacket.TPacket, filter []bpf.RawInstruction, k *kernelCounters) *afpacket.TPacket {
	zap.L().Warn("pcap: capture socket error, reopening",
		zap.String("direction", k.direction), zap.String("interface", r.cfg.Interface))
	r.readKernelStats(tp, k, true)
	tp.Close()
	lastErr := ""
	for {
		select {
		case <-r.stopCh:
			return nil
		case <-time.After(pollErrorPause):
		}
		ntp, err := r.openWhenUp(filter)
		if err != nil {
			if err.Error() != lastErr { // one line per cause, not one every pollErrorPause
				zap.L().Warn("pcap: cannot reopen capture socket yet",
					zap.String("direction", k.direction), zap.Error(err))
				lastErr = err.Error()
			}
			continue
		}
		*k = kernelCounters{direction: k.direction} // a new socket counts from zero
		zap.L().Info("pcap: capture socket reopened", zap.String("direction", k.direction))
		return ntp
	}
}

// openWhenUp opens a filtered socket once cfg.Interface exists and is up: a socket bound to a down
// interface reports POLLERR again straight away.
func (r *Recorder) openWhenUp(filter []bpf.RawInstruction) (*afpacket.TPacket, error) {
	iface, err := net.InterfaceByName(r.cfg.Interface)
	if err != nil {
		return nil, err
	}
	if iface.Flags&net.FlagUp == 0 {
		return nil, fmt.Errorf("interface %s is down", r.cfg.Interface)
	}
	return openSocket(r.cfg, filter)
}

// drainLimit bounds how long openSocket discards what a new socket queued before its filter: the
// kernel hands over the block open at that moment within the 64 ms block timeout.
const drainLimit = 100 * time.Millisecond

// openSocket opens an AF_PACKET socket with filter attached. Between creating the socket and
// attaching the filter the kernel queues every frame on the interface (ARP, SIP, other ports), so
// openSocket reads and discards the ring for up to drainLimit, or until it is empty for one poll
// timeout; packets that pass the filter in that time are discarded too.
func openSocket(cfg Config, filter []bpf.RawInstruction) (*afpacket.TPacket, error) {
	tp, err := newTPacket(cfg)
	if err != nil {
		return nil, err
	}
	if err := tp.SetBPF(filter); err != nil {
		tp.Close()
		return nil, fmt.Errorf("BPF: %w", err)
	}
	for deadline := time.Now().Add(drainLimit); time.Now().Before(deadline); {
		if _, _, err := tp.ZeroCopyReadPacketData(); err != nil {
			break // ErrTimeout: empty; ErrPoll: interface down, the capture loop reopens the socket
		}
	}
	return tp, nil
}

// newTPacket creates an AF_PACKET socket on cfg.Interface with a ring of cfg.ringBlocks() blocks of
// cfg.ringBlockSize() bytes (default 8 x 1 MiB). With TPACKET_V3 the kernel hands a whole block to
// user space (when full or after the 64 ms block timeout) and drops packets while no block is free:
// a single block dropped packets every time the capture loop held it.
func newTPacket(cfg Config) (*afpacket.TPacket, error) {
	return afpacket.NewTPacket(
		afpacket.OptInterface(cfg.Interface),
		afpacket.OptFrameSize(frameSize),
		afpacket.OptBlockSize(cfg.ringBlockSize()),
		afpacket.OptNumBlocks(cfg.ringBlocks()),
		afpacket.OptPollTimeout(100*time.Millisecond),
	)
}

// udpDstPortRangeBPF returns a BPF program that passes UDP packets whose
// destination port is in [min, max]. Assumes Ethernet + IPv4 (no IP options).
//
// BPF offsets:
//
//	[12–13] Ethernet ethertype
//	[23]    IP protocol
//	[36–37] UDP destination port  (14 Ethernet + 20 IP + 2)
func udpDstPortRangeBPF(min, max uint16) []bpf.RawInstruction {
	return compileBPF(36, min, max)
}

// udpSrcPortRangeBPF returns a BPF program that passes UDP packets whose
// source port is in [min, max]. Assumes Ethernet + IPv4 (no IP options).
//
//	[34–35] UDP source port  (14 Ethernet + 20 IP + 0)
func udpSrcPortRangeBPF(min, max uint16) []bpf.RawInstruction {
	return compileBPF(34, min, max)
}

// compileBPF generates BPF instructions: pass if IPv4 UDP && port at portOff in [min,max].
//
// Instruction layout (0-indexed):
//
//	0  ldh  [12]              — load ethertype
//	1  jeq  0x0800, 0, 5     — not IPv4 → drop (instr 7)
//	2  ldb  [23]              — load IP protocol
//	3  jeq  17, 0, 3         — not UDP → drop (instr 7)
//	4  ldh  [portOff]         — load port
//	5  jge  min, 0, 1        — port < min → drop (instr 7)
//	6  jgt  max, 0, 1        — port > max → drop (instr 7); else pass (instr 8)
//	7  ret  0                 — drop
//	8  ret  65535             — pass
func compileBPF(portOff uint32, min, max uint16) []bpf.RawInstruction {
	insns := []bpf.Instruction{
		bpf.LoadAbsolute{Off: 12, Size: 2},
		bpf.JumpIf{Cond: bpf.JumpEqual, Val: 0x0800, SkipTrue: 0, SkipFalse: 5},
		bpf.LoadAbsolute{Off: 23, Size: 1},
		bpf.JumpIf{Cond: bpf.JumpEqual, Val: 17, SkipTrue: 0, SkipFalse: 3},
		bpf.LoadAbsolute{Off: portOff, Size: 2},
		bpf.JumpIf{Cond: bpf.JumpGreaterOrEqual, Val: uint32(min), SkipTrue: 0, SkipFalse: 1},
		bpf.JumpIf{Cond: bpf.JumpGreaterThan, Val: uint32(max), SkipTrue: 0, SkipFalse: 1},
		bpf.RetConstant{Val: 0},
		bpf.RetConstant{Val: 65535},
	}
	raw, err := bpf.Assemble(insns)
	if err != nil {
		// bpf.Assemble only fails on invalid instruction types — not reachable here.
		panic(fmt.Sprintf("pcap: BPF assemble: %v", err))
	}
	return raw
}
