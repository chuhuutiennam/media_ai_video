package config

import (
	"strings"
	"testing"
)

func TestPCAPRingConfig(t *testing.T) {
	cfg, err := Load(writeTemp(t, "pcap:\n  enabled: true\n  interface: lo\n"))
	if err != nil {
		t.Fatal(err)
	}
	if pc := cfg.ToPCAPConfig(); pc.RingBlockSizeKB != 0 || pc.RingBlocks != 0 {
		t.Fatalf("unset ring keys must stay 0 (pcap defaults): %+v", pc)
	}
	cfg, err = Load(writeTemp(t, "pcap:\n  enabled: true\n  interface: lo\n  ring_block_size_kb: 2048\n  ring_blocks: 4\n"))
	if err != nil {
		t.Fatal(err)
	}
	if pc := cfg.ToPCAPConfig(); pc.RingBlockSizeKB != 2048 || pc.RingBlocks != 4 {
		t.Fatalf("ring keys not passed to pcap.Config: %+v", pc)
	}
	_, err = Load(writeTemp(t, "pcap:\n  enabled: true\n  interface: lo\n  ring_blocks: 1\n"))
	if err == nil || !strings.Contains(err.Error(), "pcap.ring_blocks") {
		t.Fatalf("ring_blocks: 1 with pcap enabled: want error naming the key, got %v", err)
	}
	if _, err := Load(writeTemp(t, "pcap:\n  enabled: false\n  ring_blocks: 1\n")); err != nil {
		t.Fatalf("pcap disabled: ring keys are not checked, got %v", err)
	}
}
