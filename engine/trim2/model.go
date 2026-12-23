package trim2

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
)

// model.bin holds the embedded gradient-boosted tree ensemble.
// KEEP v1 layout, little endian: "KEEP", version uint32 (1), features, trees,
// nodes, leaves (uint32 each); then each feature name as uint16 length + bytes;
// tree roots []int32; node feature []int32, threshold []float64, left []int32,
// right []int32; leaf values []float64.
// KEEP v2 layout (2-stage contextual stacking): "KEEP", version uint32 (2),
// stage1Bytes uint32, stage2Bytes uint32, followed by the KEEP v1 stage-1
// forest and KEEP v1 stage-2 forest.
// A child or root below zero is the leaf ^index. A node sends a row left when
// float64(row[feature]) <= threshold (inputs carry no missing values).
//
//go:embed model.bin
var modelBytes []byte

// Forest is a loaded gradient-boosted tree ensemble. When stage2 is non-nil
// (KEEP v2), ScoreWith runs stage1 on the base features, computes
// sequence-aware contextual features across all lines, and refines every line
// through stage2.
type Forest struct {
	roots  []int32
	nodes  []node
	leaf   []float64
	stage2 *Forest
	// width is one past the largest feature index any node reads. A row at
	// least this long never makes raw take its short-row exit.
	width int
}

type forest = Forest

// node is one split. threshold is the largest float32 not above the
// model's float64 threshold, so row[feature] <= threshold decides exactly as
// float64(row[feature]) <= the float64 threshold does.
type node struct {
	threshold   float32
	feature     int32
	left, right int32
}

var (
	loadOnce  sync.Once
	loaded    *forest
	loadError error
)

func model() (*forest, error) {
	loadOnce.Do(func() { loaded, loadError = parseModel(modelBytes) })
	return loaded, loadError
}

// ParseModel decodes a KEEP v1 binary model so callers (such as offline eval
// harnesses) can compare candidate models without relinking.
func ParseModel(b []byte) (*Forest, error) {
	return parseModel(b)
}

func parseModel(b []byte) (*forest, error) {
	r := bytes.NewReader(b)
	var magic [4]byte
	var version uint32
	if err := binary.Read(r, binary.LittleEndian, &magic); err != nil {
		return nil, fmt.Errorf("trim model header: %w", err)
	}
	if err := binary.Read(r, binary.LittleEndian, &version); err != nil {
		return nil, fmt.Errorf("trim model header: %w", err)
	}
	if string(magic[:]) != "KEEP" || (version != 1 && version != 2) {
		return nil, errors.New("trim model: bad magic or version")
	}
	if version == 2 {
		var len1, len2 uint32
		if err := binary.Read(r, binary.LittleEndian, &len1); err != nil {
			return nil, fmt.Errorf("trim v2 lengths: %w", err)
		}
		if err := binary.Read(r, binary.LittleEndian, &len2); err != nil {
			return nil, fmt.Errorf("trim v2 lengths: %w", err)
		}
		if uint64(16)+uint64(len1)+uint64(len2) != uint64(len(b)) {
			return nil, fmt.Errorf("trim v2 size mismatch: %d+%d+16 != %d", len1, len2, len(b))
		}
		s1, err := parseSingleForest(b[16:16+len1], FeatureNames)
		if err != nil {
			return nil, fmt.Errorf("trim v2 stage1: %w", err)
		}
		s2Names := append(append([]string(nil), FeatureNames...), Stage2FeatureNames...)
		s2, err := parseSingleForest(b[16+len1:], s2Names)
		if err != nil {
			return nil, fmt.Errorf("trim v2 stage2: %w", err)
		}
		s1.stage2 = s2
		return s1, nil
	}
	return parseSingleForest(b, FeatureNames)
}

func parseSingleForest(b []byte, expectedNames []string) (*forest, error) {
	r := bytes.NewReader(b)
	var head struct {
		Magic                                   [4]byte
		Version, Features, Trees, Nodes, Leaves uint32
	}
	if err := binary.Read(r, binary.LittleEndian, &head); err != nil {
		return nil, fmt.Errorf("trim model header: %w", err)
	}
	if string(head.Magic[:]) != "KEEP" || head.Version != 1 {
		return nil, errors.New("trim model: bad magic or version")
	}
	expN := len(expectedNames)
	if int(head.Features) != expN || head.Trees == 0 || head.Nodes > 1<<24 || head.Leaves > 1<<24 {
		return nil, fmt.Errorf("trim model: %d features, %d trees, %d nodes, %d leaves (expected %d features)",
			head.Features, head.Trees, head.Nodes, head.Leaves, expN)
	}
	size := 24 + 4*uint64(head.Trees) + 20*uint64(head.Nodes) + 8*uint64(head.Leaves)
	for _, name := range expectedNames {
		size += 2 + uint64(len(name))
	}
	if size != uint64(len(b)) {
		return nil, fmt.Errorf("trim model: header implies %d bytes, model has %d", size, len(b))
	}
	for i := range expN {
		var n uint16
		if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
			return nil, fmt.Errorf("trim model feature names: %w", err)
		}
		name := make([]byte, n)
		if _, err := r.Read(name); err != nil || string(name) != expectedNames[i] {
			return nil, fmt.Errorf("trim model feature %d is %q, package has %q", i, name, expectedNames[i])
		}
	}
	roots := make([]int32, head.Trees)
	feature := make([]int32, head.Nodes)
	threshold := make([]float64, head.Nodes)
	left := make([]int32, head.Nodes)
	right := make([]int32, head.Nodes)
	leaf := make([]float64, head.Leaves)
	for _, part := range []any{roots, feature, threshold, left, right, leaf} {
		if err := binary.Read(r, binary.LittleEndian, part); err != nil {
			return nil, fmt.Errorf("trim model body: %w", err)
		}
	}
	if r.Len() != 0 {
		return nil, fmt.Errorf("trim model: %d trailing bytes", r.Len())
	}
	nodes, leaves := int32(head.Nodes), int32(head.Leaves)
	valid := func(c int32) bool { return c >= 0 && c < nodes || c < 0 && ^c < leaves }
	for _, c := range roots {
		if !valid(c) {
			return nil, errors.New("trim model: root out of range")
		}
	}
	for i, v := range leaf {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("trim model: leaf %d non-finite", i)
		}
	}
	m := &forest{roots: roots, nodes: make([]node, head.Nodes), leaf: leaf}
	for i := range feature {
		if feature[i] < 0 || int(feature[i]) >= expN || !valid(left[i]) || !valid(right[i]) ||
			left[i] >= 0 && left[i] <= int32(i) || right[i] >= 0 && right[i] <= int32(i) ||
			math.IsNaN(threshold[i]) || math.IsInf(threshold[i], 0) {
			return nil, fmt.Errorf("trim model: node %d out of range", i)
		}
		t := float32(threshold[i])
		if float64(t) > threshold[i] {
			t = math.Nextafter32(t, float32(math.Inf(-1)))
		}
		m.nodes[i] = node{threshold: t, feature: feature[i], left: left[i], right: right[i]}
		m.width = max(m.width, int(feature[i])+1)
	}
	return m, nil
}

// Raw returns the raw tree-sum score for one feature row.
func (m *forest) Raw(row []float32) float64 { return m.raw(row) }

// Probability returns the sigmoid keep probability for one feature row.
func (m *forest) Probability(row []float32) float64 { return m.probability(row) }

// raw is the sum of the trees' leaf values for one row, trees in order.
func (m *forest) raw(row []float32) float64 {
	sum := 0.0
	for _, i := range m.roots {
		for i >= 0 {
			nd := &m.nodes[i]
			if int(nd.feature) >= len(row) {
				return 0
			}
			if row[nd.feature] <= nd.threshold {
				i = nd.left
			} else {
				i = nd.right
			}
		}
		sum += m.leaf[^i]
	}
	return sum
}

func (m *forest) probability(row []float32) float64 {
	return sigmoid(m.raw(row))
}

func sigmoid(raw float64) float64 { return 1 / (1 + exp(-raw)) }

// rawBlock is how many rows rawRows walks through each tree together.
const rawBlock = 64

// rawRows sets out[i] = m.raw(rows[i]) for every row not marked in skip
// (skip may be nil) and leaves skipped entries untouched. It walks a block of
// rows through one tree before moving to the next, so each tree's nodes stay
// in cache across the block instead of streaming the whole model once per
// row. Every row still adds its leaves in tree order, so each result is
// bit-identical to raw.
func (m *forest) rawRows(rows [][]float32, skip []bool, out []float64) {
	idx := make([]int, 0, len(rows))
	for i, row := range rows {
		switch {
		case skip != nil && skip[i]:
		case len(row) < m.width:
			out[i] = m.raw(row) // keeps raw's short-row behaviour exactly
		default:
			idx = append(idx, i)
		}
	}
	var sums [rawBlock]float64
	var blk [rawBlock][]float32
	nodes, leaf := m.nodes, m.leaf
	for start := 0; start < len(idx); start += rawBlock {
		b := idx[start:min(start+rawBlock, len(idx))]
		for j, i := range b {
			blk[j], sums[j] = rows[i], 0
		}
		for _, root := range m.roots {
			for j := range b {
				row, i := blk[j], root
				for i >= 0 {
					nd := &nodes[i]
					if row[nd.feature] <= nd.threshold {
						i = nd.left
					} else {
						i = nd.right
					}
				}
				sums[j] += leaf[^i]
			}
		}
		for j, i := range b {
			out[i] = sums[j]
		}
	}
}

// exp and expmulti are math.Exp's portable code from Go's src/math/exp.go.
// Copyright 2009 The Go Authors. All rights reserved. Use of this source code
// is governed by a BSD-style license that can be found in the LICENSE-go file.
// From FreeBSD's e_exp.c: Copyright (C) 2004 by Sun Microsystems, Inc. All
// rights reserved. Permission to use, copy, modify, and distribute this
// software is freely granted, provided that this notice is preserved.
func exp(x float64) float64 {
	const (
		Ln2Hi = 6.93147180369123816490e-01
		Ln2Lo = 1.90821492927058770002e-10
		Log2e = 1.44269504088896338700e+00

		Overflow  = 7.09782712893383973096e+02
		Underflow = -7.45133219101941108420e+02
		NearZero  = 1.0 / (1 << 28)
	)
	switch {
	case math.IsNaN(x):
		return x
	case x > Overflow:
		return math.Inf(1)
	case x < Underflow:
		return 0
	case -NearZero < x && x < NearZero:
		return 1 + x
	}
	var k int
	switch {
	case x < 0:
		k = int(float64(Log2e*x) - 0.5)
	case x > 0:
		k = int(float64(Log2e*x) + 0.5)
	}
	hi := x - float64(float64(k)*Ln2Hi)
	lo := float64(k) * Ln2Lo
	return expmulti(hi, lo, k)
}

func expmulti(hi, lo float64, k int) float64 {
	const (
		P1 = 1.66666666666666657415e-01
		P2 = -2.77777777770155933842e-03
		P3 = 6.61375632143793436117e-05
		P4 = -1.65339022054652515390e-06
		P5 = 4.13813679705723846039e-08
	)
	r := hi - lo
	t := r * r
	c := r - float64(t*(P1+float64(t*(P2+float64(t*(P3+float64(t*(P4+float64(t*P5)))))))))
	y := 1 - ((lo - float64(r*c)/(2-c)) - hi)
	return math.Ldexp(y, k)
}

// ModelInfo describes the embedded model for logs and reports.
func ModelInfo() (string, error) {
	m, err := model()
	if err != nil {
		return "", err
	}
	if m.stage2 != nil {
		return fmt.Sprintf("2-stage (%d+%d trees, %d+%d nodes, %d+%d features, %d bytes)",
			len(m.roots), len(m.stage2.roots), len(m.nodes), len(m.stage2.nodes),
			nFeatures, nStage2Features, len(modelBytes)), nil
	}
	return fmt.Sprintf("%d trees, %d nodes, %d features, %d bytes", len(m.roots), len(m.nodes), nFeatures, len(modelBytes)), nil
}
