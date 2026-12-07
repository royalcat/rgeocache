package savev2

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/dustin/go-humanize"
	savev1proto "github.com/royalcat/rgeocache/cachesaver/save/v1/proto"
	savev2proto "github.com/royalcat/rgeocache/cachesaver/save/v2/proto"
	"google.golang.org/protobuf/proto"
)

// printCacheSizeAnalysisFromHeader prints the non-KDBH parts from the header.
func printCacheSizeAnalysisFromHeader(header *savev2proto.V2Header) {
	fmt.Printf("Metadata size: %s\n", humanize.Bytes(uint64(header.MetadataSize)))
	fmt.Printf("Strings index size: %s\n", humanize.Bytes(uint64(header.StringsIndexSize)))
	fmt.Printf("Strings data size: %s\n", humanize.Bytes(uint64(header.StringsDataSize)))
	fmt.Printf("Zones size: %s\n", humanize.Bytes(uint64(header.ZonesSize)))
}

// PrintCacheAnalysis reads a v2 cache from r and prints a human-readable size
// breakdown. The reader must be positioned immediately after the magic bytes and
// compatibility level (i.e., at the first byte of the header size field).
func PrintCacheAnalysis(r io.Reader) error {
	// 1. Read V2Header.
	var headerSize uint32
	if err := binary.Read(r, binary.LittleEndian, &headerSize); err != nil {
		return fmt.Errorf("v2 analyze: failed to read header size: %w", err)
	}

	headerBytes := make([]byte, headerSize)
	if _, err := io.ReadFull(r, headerBytes); err != nil {
		return fmt.Errorf("v2 analyze: failed to read header: %w", err)
	}
	var header savev2proto.V2Header
	if err := proto.Unmarshal(headerBytes, &header); err != nil {
		return fmt.Errorf("v2 analyze: failed to unmarshal header: %w", err)
	}

	var metadata savev1proto.CacheMetadata
	if err := readProto(r, header.MetadataSize, &metadata); err != nil {
		return fmt.Errorf("v2 analyze: failed to read metadata: %w", err)
	}

	fmt.Printf("Metadata: %v\n", metadata.String())

	// Header size itself (the uint32 we just read + the proto blob)
	headerOverhead := uint64(4 + headerSize)

	printCacheSizeAnalysisFromHeader(&header)

	// 2. Skip string index + string data + zones to reach the KDBH block. Metadata already has been readen
	skipSize := int64(header.StringsIndexSize) + int64(header.StringsDataSize) + int64(header.ZonesSize)
	if _, err := io.CopyN(io.Discard, r, skipSize); err != nil {
		return fmt.Errorf("v2 analyze: failed to skip to KDBH: %w", err)
	}

	// 3. Read KDBH header (32 bytes).
	var kdbhHeader [32]byte
	if _, err := io.ReadFull(r, kdbhHeader[:]); err != nil {
		return fmt.Errorf("v2 analyze: failed to read KDBH header: %w", err)
	}
	var diskMagic [4]byte
	copy(diskMagic[:], kdbhHeader[0:4])
	if string(diskMagic[:]) != "KDBH" {
		return fmt.Errorf("v2 analyze: invalid KDBH magic %q", diskMagic[:])
	}
	nodeSize := binary.LittleEndian.Uint64(kdbhHeader[8:16])
	numPoints := binary.LittleEndian.Uint64(kdbhHeader[16:24])

	// 4. Skip tree indices (N*8) + tree coordinates (N*16) to reach the offset table.
	treeSize := int64(numPoints*8 + numPoints*16)
	if _, err := io.CopyN(io.Discard, r, treeSize); err != nil {
		return fmt.Errorf("v2 analyze: failed to skip KDBH tree: %w", err)
	}

	// 5. Read the data offset table ((N+1)*8 bytes).
	offsetCount := numPoints + 1
	offsetTable := make([]int64, offsetCount)
	for i := range offsetCount {
		var buf [8]byte
		if _, err := io.ReadFull(r, buf[:]); err != nil {
			return fmt.Errorf("v2 analyze: failed to read offset[%d]: %w", i, err)
		}
		offsetTable[i] = int64(binary.LittleEndian.Uint64(buf[:]))
	}
	totalBlobSize := offsetTable[numPoints] // last cumulative offset = total blob data size

	// 6. Compute and print KDBH breakdown.
	indicesSize := numPoints * 8
	coordsSize := numPoints * 16
	offsetsSize := offsetCount * 8
	kdbhTotal := uint64(32+indicesSize+coordsSize+offsetsSize) + uint64(totalBlobSize)

	fmt.Printf("Points count: %d (node size: %d)\n", numPoints, nodeSize)
	fmt.Printf("  Tree indices: %s\n", humanize.Bytes(indicesSize))
	fmt.Printf("  Tree coords:  %s\n", humanize.Bytes(coordsSize))
	fmt.Printf("  Data offsets: %s\n", humanize.Bytes(offsetsSize))
	fmt.Printf("  Data blobs:   %s\n", humanize.Bytes(uint64(totalBlobSize)))
	fmt.Printf("Points (KDBH) total: %s\n", humanize.Bytes(kdbhTotal))

	// 7. Skip the point blobs to reach the optional trailing graph section.
	if _, err := io.CopyN(io.Discard, r, totalBlobSize); err != nil {
		return fmt.Errorf("v2 analyze: failed to skip point blobs: %w", err)
	}
	graphSize, err := printGraphSectionAnalysis(r)
	if err != nil {
		return err
	}

	// 8. Grand total.
	totalSize := headerOverhead +
		uint64(header.MetadataSize) +
		uint64(header.StringsIndexSize) +
		uint64(header.StringsDataSize) +
		uint64(header.ZonesSize) +
		kdbhTotal +
		graphSize
	fmt.Printf("Total uncompressed size: %s\n", humanize.Bytes(totalSize))

	return nil
}

// printGraphSectionAnalysis reads the optional trailing road-graph section
// (see graph.go for its layout) from r, prints its size breakdown and returns
// the number of bytes it occupies. A reader already at EOF means the cache has
// no graph section, which is not an error and contributes zero bytes.
func printGraphSectionAnalysis(r io.Reader) (uint64, error) {
	var header [graphHeaderSize]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		if errors.Is(err, io.EOF) {
			fmt.Println("Road graph: none")
			return 0, nil
		}
		return 0, fmt.Errorf("v2 analyze: failed to read graph header: %w", err)
	}
	if !bytes.Equal(header[0:4], []byte(graphMagic)) {
		return 0, fmt.Errorf("v2 analyze: invalid graph magic %q", header[0:4])
	}

	version := binary.LittleEndian.Uint32(header[4:8])
	flags := binary.LittleEndian.Uint32(header[8:12])
	edgeCount := binary.LittleEndian.Uint64(header[12:20])
	totalSize := binary.LittleEndian.Uint64(header[28:36])

	expectedTotal := uint64(graphHeaderSize) + uint64(graphEdgeIndexSize(edgeCount))
	if totalSize != expectedTotal {
		return 0, fmt.Errorf(
			"v2 analyze: graph section size mismatch: header says %d bytes, want %d",
			totalSize, expectedTotal,
		)
	}

	fmt.Printf("Road graph edges: %d (version %d, flags 0x%x)\n", edgeCount, version, flags)
	fmt.Printf("  Graph header: %s\n", humanize.Bytes(graphHeaderSize))
	fmt.Printf("  Edge indices: %s\n", humanize.Bytes(edgeCount*8))
	fmt.Printf("  Edge coords:  %s\n", humanize.Bytes(edgeCount*16))
	fmt.Printf("  Edge offsets: %s\n", humanize.Bytes((edgeCount+1)*8))
	fmt.Printf("  Edge records: %s\n", humanize.Bytes(edgeCount*graphEdgeRecordSize))
	fmt.Printf("Road graph total: %s\n", humanize.Bytes(expectedTotal))

	return expectedTotal, nil
}
