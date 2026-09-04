// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package cxl_host

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFakeDaxSplitter_Split(t *testing.T) {
	splitter := &FakeDaxSplitter{}

	sizes := []int64{16 * 1024 * 1024 * 1024, 16 * 1024 * 1024 * 1024} // 2x 16GB
	devices, _, err := splitter.Split("/sys/bus/dax/devices/dax0.0", 0, sizes)
	if err != nil {
		t.Fatalf("Split() unexpected error: %v", err)
	}

	if len(devices) != len(sizes) {
		t.Fatalf("expected %d devices, got %d", len(sizes), len(devices))
	}
}

func TestFakeDaxSplitter_SplitWithOffset(t *testing.T) {
	splitter := &FakeDaxSplitter{}

	sizes := []int64{8 * 1024 * 1024 * 1024} // 8GB
	offset := int64(4 * 1024 * 1024 * 1024)  // 4GB offset
	devices, _, err := splitter.Split("/sys/bus/dax/devices/dax0.0", offset, sizes)
	if err != nil {
		t.Fatalf("Split() unexpected error: %v", err)
	}

	// FakeDaxSplitter returns only the requested devices (no pad device).
	if len(devices) != len(sizes) {
		t.Fatalf("expected %d devices, got %d", len(sizes), len(devices))
	}
}

func TestFakeDaxSplitter_Destroy(t *testing.T) {
	splitter := &FakeDaxSplitter{}

	// Create some devices first.
	sizes := []int64{16 * 1024 * 1024 * 1024, 16 * 1024 * 1024 * 1024}
	_, _, err := splitter.Split("/sys/bus/dax/devices/dax0.0", 0, sizes)
	if err != nil {
		t.Fatalf("Split() unexpected error: %v", err)
	}

	// Destroy them.
	err = splitter.Destroy("/sys/bus/dax/devices/dax0.0/dax_region", splitter.CreatedDevices)
	if err != nil {
		t.Fatalf("Destroy() unexpected error: %v", err)
	}

	if len(splitter.CreatedDevices) != 0 {
		t.Fatalf("expected no devices after Destroy(), got %d", len(splitter.CreatedDevices))
	}
}

func TestPMDSizeAlignment(t *testing.T) {
	splitter := &FakeDaxSplitter{}

	// Unaligned size should fail.
	sizes := []int64{16*1024*1024*1024 + 1024} // 16GB + 1KB
	_, _, err := splitter.Split("/sys/bus/dax/devices/dax0.0", 0, sizes)
	if err == nil {
		t.Fatal("expected error for unaligned size, got nil")
	}
}

func TestResolveRegionPath(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{
			name:    "empty path",
			input:   "",
			wantErr: true,
		},
		{
			name:    "non-existent path",
			input:   "/sys/bus/dax/devices/dax99.0",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := resolveRegionPath(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("resolveRegionPath() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestWriteSysfsFile(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test_size")

	err := writeSysfsFile(testFile, "12345")
	if err != nil {
		t.Fatalf("writeSysfsFile() unexpected error: %v", err)
	}

	content, err := os.ReadFile(testFile)
	if err != nil {
		t.Fatalf("ReadFile() unexpected error: %v", err)
	}

	if string(content) != "12345" {
		t.Errorf("expected '12345', got '%s'", string(content))
	}
}
