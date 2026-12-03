// Package pcap captures RTP packets via AF_PACKET and writes them to PCAP files
// for Wireshark analysis. Capture runs in a dedicated goroutine pair (ingress/egress)
// independent of the RTP media path — if the capture queue fills, packets are dropped
// from the PCAP file, not from the media path.
//
// Linux only: AF_PACKET requires CAP_NET_RAW and is not available on other platforms.
package pcap

import "fmt"

// Config configures the PCAP recorder.
type Config struct {
	Interface string // network interface to capture on (e.g. "eth0")
	OutputDir string // directory for PCAP output files
	PortMin   uint16 // start of RTP port range (from rtp.port_start)
	PortMax   uint16 // end of RTP port range (from rtp.port_end)
	QueueSize int    // bounded capture queue size per direction; drops when full
	SnapLen   uint32 // max bytes per captured packet (0 → 65535)
	// AF_PACKET ring per direction: RingBlocks blocks of RingBlockSizeKB KiB (0 → 8 x 1024 KiB).
	// The kernel hands a whole block to user space and drops packets while it has no free block,
	// so the ring needs at least 2 blocks. A block holds no frame longer than itself minus its header,
	// so blocks are at least 128 KiB. The kernel allocates each block as a power-of-two number of pages
	// (4160 KiB takes 8 MiB), so the block size must be a power of two. Rings are kernel memory outside
	// the pod's memory limit (one per direction), so a ring is at most 256 MiB.
	RingBlockSizeKB int
	RingBlocks      int
	Rotate          RotateConfig
}

// RotateConfig controls PCAP file rotation.
type RotateConfig struct {
	MaxSizeMB int // rotate when file exceeds this size; 0 → no rotation
	MaxFiles  int // keep at most this many files per direction; 0 → unlimited
}

// Stats is a snapshot of recorder counters.
type Stats struct {
	Packets       uint64 // total packets written
	Bytes         uint64 // total bytes written (raw packet bytes, excluding PCAP overhead)
	Dropped       uint64 // packets dropped because capture queue was full
	WriteErrs     uint64 // PCAP write errors
	KernelDropped uint64 // packets the kernel dropped because the AF_PACKET ring was full (both directions)
	RingFreezes   uint64 // times the kernel found no free ring block (TPACKET_V3, both directions)
}

const (
	frameSize = 64 << 10 // afpacket frame size; a ring block must be a multiple of it (powers of two from minRingBlock are)
	// TPACKET_V3 truncates a frame to the block size minus the block header: a 64 KiB block cuts
	// frames near 64 KiB (65549 → 65406 bytes on lo), so the smallest block is two frames.
	minRingBlock      = 2 * frameSize
	defaultRingBlocks = 8
	defaultRingBlock  = 1 << 20
	maxRingBlocks     = 1024
	maxRingBytes      = 256 << 20 // per direction; kernel memory, not counted in the pod's memory limit
	maxRingBlock      = maxRingBytes / 2 // the ring has at least 2 blocks
)

// ValidateRing checks RingBlockSizeKB and RingBlocks (errors name the YAML keys under pcap).
func (c Config) ValidateRing() error {
	if kb := c.RingBlockSizeKB; kb != 0 && (kb < minRingBlock>>10 || kb > maxRingBlock>>10 || kb&(kb-1) != 0) {
		return fmt.Errorf("ring_block_size_kb must be 0 (default %d) or a power of two in %d..%d, got %d",
			defaultRingBlock>>10, minRingBlock>>10, maxRingBlock>>10, kb)
	}
	if n := c.RingBlocks; n != 0 && (n < 2 || n > maxRingBlocks) {
		return fmt.Errorf("ring_blocks must be 0 (default %d) or 2..%d, got %d", defaultRingBlocks, maxRingBlocks, n)
	}
	if total := int64(c.ringBlockSize()) * int64(c.ringBlocks()); total > maxRingBytes {
		return fmt.Errorf("ring_block_size_kb x ring_blocks must be at most %d KiB (%d MiB) per direction, got %d KiB",
			maxRingBytes>>10, maxRingBytes>>20, total>>10)
	}
	return nil
}

func (c Config) ringBlockSize() int {
	if c.RingBlockSizeKB == 0 {
		return defaultRingBlock
	}
	return c.RingBlockSizeKB << 10
}

func (c Config) ringBlocks() int {
	if c.RingBlocks == 0 {
		return defaultRingBlocks
	}
	return c.RingBlocks
}

func (c Config) snapLen() uint32 {
	if c.SnapLen == 0 {
		return 65535
	}
	return c.SnapLen
}

func (c Config) queueSize() int {
	if c.QueueSize <= 0 {
		return 8192
	}
	return c.QueueSize
}
