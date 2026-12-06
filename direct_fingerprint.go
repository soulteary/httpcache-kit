package httpcache

import (
	"math/bits"
	"runtime"

	"lukechampine.com/blake3/guts"
)

// stageFingerprint uses the upstream BLAKE3 compression functions directly so
// that fragmented HTTP reads retain at most one 64-byte input block. The normal
// streaming hasher reserves a 16 KiB SIMD batch of original bytes. Full batches
// here are compressed directly from the caller's slice, without retaining it.
type stageFingerprint struct {
	stack  [64][8]uint32
	chunks uint64
	root   [32]byte // root digest when complete chunks form a single subtree
	cv     [8]uint32
	blocks int
	tail   [guts.BlockSize]byte
	used   int
}

func rootSum(node guts.Node) [32]byte {
	node.Flags |= guts.FlagRoot
	words := guts.CompressNode(node)
	out := guts.WordsToBytes(words)
	return [32]byte(out[:32])
}

func (f *stageFingerprint) appendTree(node guts.Node, height int) {
	count := uint64(1) << height
	for f.chunks&(uint64(1)<<height) != 0 {
		node = guts.ParentNode(f.stack[height], guts.ChainingValue(node), &guts.IV, 0)
		height++
	}
	f.stack[height] = guts.ChainingValue(node)
	f.chunks += count
	// Save a digest, not the uncompressed final block of a one-chunk tree.
	if f.chunks == uint64(1)<<height {
		f.root = rootSum(node)
	}
}

func (f *stageFingerprint) tailNode(flags uint32) guts.Node {
	cv := f.cv
	if f.blocks == 0 {
		cv = guts.IV
		flags |= guts.FlagChunkStart
	}
	return guts.Node{CV: cv, Block: guts.PadBlock(f.tail[:f.used]), Counter: f.chunks, BlockLen: uint32(f.used), Flags: flags}
}

// appendBatches reduces an aligned, power-of-two subtree from the caller's
// slice. Upstream SIMD can compress its independent batches concurrently.
// Additional goroutines share the request worker limit. Only CVs are retained.
func (f *stageFingerprint) appendBatches(p []byte) int {
	const batch = guts.MaxSIMD * guts.ChunkSize
	const baseHeight = 4 // log2(guts.MaxSIMD)
	const maxBatches = 8
	height := min(bits.Len(uint(min(len(p)/batch, maxBatches)))-1, bits.TrailingZeros64(f.chunks/guts.MaxSIMD))
	count := 1 << height
	extra := max(0, min(count/2, runtime.GOMAXPROCS(0))-1)
	if count > 1 && (extra == 0 || acquireVerificationWorkers(int64(extra))) {
		var cvs [maxBatches][8]uint32
		guts.CompressBuffers(cvs[:count], p[:count*batch], &guts.IV, f.chunks, 0)
		if extra != 0 {
			activeVerificationWorkers.Add(-int64(extra))
		}
		f.appendTree(guts.MergeEigentree(cvs[:count], &guts.IV, 0), baseHeight+height)
		return count * batch
	}
	node := guts.CompressBuffer((*[batch]byte)(p), batch, &guts.IV, f.chunks, 0)
	f.appendTree(node, baseHeight)
	return batch
}

func (f *stageFingerprint) Write(p []byte) (int, error) {
	const batch = guts.MaxSIMD * guts.ChunkSize
	n := len(p)
	for len(p) != 0 {
		if f.used == 0 && f.blocks == 0 && len(p) >= guts.ChunkSize {
			if f.chunks%guts.MaxSIMD == 0 && len(p) >= batch {
				consumed := f.appendBatches(p)
				p = p[consumed:]
			} else {
				f.appendTree(guts.CompressSlice(p[:guts.ChunkSize], &guts.IV, f.chunks, 0), 0)
				p = p[guts.ChunkSize:]
			}
			continue
		}
		if f.used == guts.BlockSize {
			f.cv = guts.ChainingValue(f.tailNode(0))
			f.blocks++
			f.used = 0
		}
		taken := copy(f.tail[f.used:], p)
		f.used += taken
		p = p[taken:]
		if f.blocks == guts.ChunkSize/guts.BlockSize-1 && f.used == guts.BlockSize {
			f.appendTree(f.tailNode(guts.FlagChunkEnd), 0)
			f.blocks, f.used = 0, 0
		}
	}
	return n, nil
}

func (f *stageFingerprint) digest() [32]byte {
	occupied := f.chunks
	var node guts.Node
	var cv [8]uint32
	if f.used != 0 || occupied == 0 {
		node = f.tailNode(guts.FlagChunkEnd)
		if occupied == 0 {
			return rootSum(node)
		}
		cv = guts.ChainingValue(node)
	} else {
		if occupied&(occupied-1) == 0 {
			return f.root
		}
		cv = f.stack[bits.TrailingZeros64(occupied)]
		occupied &= occupied - 1
	}
	for occupied != 0 {
		node = guts.ParentNode(f.stack[bits.TrailingZeros64(occupied)], cv, &guts.IV, 0)
		occupied &= occupied - 1
		if occupied != 0 {
			cv = guts.ChainingValue(node)
		}
	}
	return rootSum(node)
}

func (f *stageFingerprint) Sum(b []byte) []byte {
	digest := f.digest()
	return append(b, digest[:]...)
}
