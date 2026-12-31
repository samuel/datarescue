package hfs

import (
	"bytes"
	"encoding/binary"
	"testing"

	"samuelks.com/datarescue/internal/testfixture"
)

// A leaf whose forward link is lost ends the chain as cleanly as the last one,
// so only the catalog header can tell that files are missing.
func TestLeafChainCutShortIsReportedAndSwept(t *testing.T) {
	t.Parallel()
	data := bytes.Clone(testfixture.Bytes(t, testImagePath))
	v, err := openBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	want, issues, err := v.List()
	if err != nil || len(issues) != 0 {
		t.Fatalf("the sound volume: %v, %v", issues, err)
	}
	mdb := v.MDB
	start := int64(mdb.AllocationStartBlock)*512 + int64(mdb.CatalogFileExtentsRecord[0].StartBlock)*v.blockBytes()
	catalog := data[start:]
	first := binary.BigEndian.Uint32(catalog[14+10:])
	node := catalog[int(first)*512:]
	if binary.BigEndian.Uint32(node) == 0 {
		t.Skip("the fixture's catalog has a single leaf")
	}
	clear(node[:4])

	v, err = openBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	got, issues, err := v.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) == 0 {
		t.Error("the short chain was not reported")
	}
	if len(got) != len(want) {
		t.Errorf("listed %d entries; want %d", len(got), len(want))
	}
}
