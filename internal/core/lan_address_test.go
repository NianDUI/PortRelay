package core

import (
	"fmt"
	"path/filepath"
	"testing"
)

func TestLANAddressExhaustionAndPersistence(t *testing.T) {
	h := &syncHub{data: registry{Addresses: map[string]string{}}, changed: make(chan struct{}), path: filepath.Join(t.TempDir(), "registry.json")}
	for i := 1; i <= 254; i++ {
		h.data.Addresses[fmt.Sprint(i)] = fmt.Sprintf("10.91.1.%d", i)
	}
	if _, err := h.lanAddress("next", false); err == nil {
		t.Fatal("allocated a reserved address")
	}
	if h.data.Sequence != 0 {
		t.Fatal("invalid request committed")
	}
	if _, err := h.lanAddress("111", true); err != nil {
		t.Fatal(err)
	}
	res, err := h.lanAddress("next", false)
	if err != nil || res.Address != "10.91.1.111" {
		t.Fatal(res.Address, err)
	}
	if _, err = h.lanAddress("next", false); err != nil || h.data.Sequence != 2 {
		t.Fatal("unnecessary registry write")
	}
	if _, err = h.lanAddress("absent", true); err != nil || h.data.Sequence != 2 {
		t.Fatal("unexpected update")
	}
}
