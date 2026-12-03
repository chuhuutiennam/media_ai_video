package pcap

import (
	"strings"
	"testing"
)

// Ring AF_PACKET: 1 block làm kernel bỏ gói trong lúc user-space giữ block đó, nên mặc định
// nhiều block và cấu hình 1 block bị từ chối.
func TestRingDefaultsAndValidation(t *testing.T) {
	var c Config
	if c.ringBlockSize() != 1<<20 || c.ringBlocks() != 8 {
		t.Fatalf("default ring = %d bytes x %d blocks, want 1 MiB x 8", c.ringBlockSize(), c.ringBlocks())
	}
	if err := c.ValidateRing(); err != nil {
		t.Fatalf("default ring: %v", err)
	}
	c = Config{RingBlockSizeKB: 2048, RingBlocks: 4}
	if err := c.ValidateRing(); err != nil || c.ringBlockSize() != 2<<20 || c.ringBlocks() != 4 {
		t.Fatalf("2048 KiB x 4: %d x %d, %v", c.ringBlockSize(), c.ringBlocks(), err)
	}
	// Ít nhất 2 block và tổng tối đa 256 MiB mỗi chiều (bộ nhớ kernel, không tính vào giới hạn của pod):
	// block lớn nhất là 128 MiB.
	for name, good := range map[string]Config{
		"128 MiB x 2":   {RingBlockSizeKB: 128 << 10, RingBlocks: 2},
		"256 KiB":       {RingBlockSizeKB: 256},
		"256 KiB x 1024": {RingBlockSizeKB: 256, RingBlocks: 1024},
	} {
		if err := good.ValidateRing(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, bad := range map[string]Config{
		"block not a multiple of 64 KiB": {RingBlockSizeKB: 200},
		// Review6 #1: kernel cấp mỗi block 2^order trang: block 4160 KiB x 8 tốn 64 MiB thay vì 32,5 MiB.
		"block 192 KiB, not a power of two":  {RingBlockSizeKB: 192},
		"block 4160 KiB, not a power of two": {RingBlockSizeKB: 4160, RingBlocks: 8},
		"block below 64 KiB":             {RingBlockSizeKB: 32},
		// R4: TPACKET_V3 không ghi được frame dài hơn block trừ header: block 64 KiB cắt frame ~64 KiB.
		"block 64 KiB":        {RingBlockSizeKB: 64},
		"block above 128 MiB": {RingBlockSizeKB: 128<<10 + 64, RingBlocks: 2},
		"negative block":      {RingBlockSizeKB: -64},
		"one block":           {RingBlocks: 1},
		"negative blocks":     {RingBlocks: -1},
		"too many blocks":     {RingBlocks: 2000},
		"ring above 256 MiB":  {RingBlockSizeKB: 64 << 10, RingBlocks: 5},
	} {
		if err := bad.ValidateRing(); err == nil {
			t.Errorf("%s (%+v): want error", name, bad)
		}
	}
}

// R4, G5: thông báo lỗi nêu đúng giới hạn: block 128 KiB..128 MiB, ring tối đa 256 MiB mỗi chiều.
func TestRingBlockSizeErrorNamesLimits(t *testing.T) {
	err := Config{RingBlockSizeKB: 64}.ValidateRing()
	if err == nil || !strings.Contains(err.Error(), "128..131072") {
		t.Fatalf("error %v, want the range 128..131072", err)
	}
	if err := (Config{RingBlockSizeKB: 192}).ValidateRing(); err == nil || !strings.Contains(err.Error(), "power of two") {
		t.Fatalf("error %v, want power of two", err)
	}
	// Review6 #9: tổng in theo KiB: 256,5 MiB không được báo là "got 256 MiB".
	err = Config{RingBlockSizeKB: 512, RingBlocks: 513}.ValidateRing()
	if err == nil || !strings.Contains(err.Error(), "at most 262144 KiB") || !strings.Contains(err.Error(), "got 262656 KiB") {
		t.Fatalf("error %v, want the 262144 KiB limit and the total 262656 KiB", err)
	}
}
