package wii

import (
	"encoding/binary"
	"testing"
)

// header builds a Wii disc header with the given fields.
func header(gameID, title string) []byte {
	b := make([]byte, HeaderSize)
	copy(b[gameIDOffset:], gameID)
	binary.BigEndian.PutUint32(b[magicOffset:], magic)
	copy(b[titleOffset:], title)
	return b
}

func TestIdentifyReadsAWiiHeader(t *testing.T) {
	t.Parallel()
	h, ok := Identify(header("R1ME01", "Super Cool Game"))
	if !ok {
		t.Fatal("Identify rejected a Wii header")
	}
	if h.GameID != "R1ME01" {
		t.Errorf("GameID = %q; want R1ME01", h.GameID)
	}
	if h.Title != "Super Cool Game" {
		t.Errorf("Title = %q; want Super Cool Game", h.Title)
	}
	if got, want := h.Describe(), `"Super Cool Game" (R1ME01)`; got != want {
		t.Errorf("Describe = %q; want %q", got, want)
	}
}

func TestIdentifyTrimsTheFixedWidthFields(t *testing.T) {
	t.Parallel()
	h, ok := Identify(header("R1ME01", "  Super Cool Game  "))
	if !ok {
		t.Fatal("Identify rejected a Wii header")
	}
	if h.Title != "Super Cool Game" {
		t.Errorf("Title = %q; want the padding trimmed", h.Title)
	}
}

// The title and ID come off a medium that may be damaged, so a control
// character must not reach the terminal as one.
func TestIdentifyDropsControlCharacters(t *testing.T) {
	t.Parallel()
	h, ok := Identify(header("R3\x1bE01", "Super\x1b Cool\nGame"))
	if !ok {
		t.Fatal("Identify rejected a Wii header")
	}
	if h.GameID != "R3E01" {
		t.Errorf("GameID = %q; want the escape dropped", h.GameID)
	}
	if h.Title != "Super CoolGame" {
		t.Errorf("Title = %q; want the control characters dropped", h.Title)
	}
}

func TestIdentifyRejectsAHeaderWithoutTheMagic(t *testing.T) {
	t.Parallel()
	b := header("R1ME01", "Super Cool Game")
	binary.BigEndian.PutUint32(b[magicOffset:], 0x12345678)
	if _, ok := Identify(b); ok {
		t.Error("Identify accepted a header without the Wii magic")
	}
}

// A GameCube disc puts its own magic at 0x1C, so the Wii word is absent and the
// two must not be confused.
func TestIdentifyRejectsAGameCubeDisc(t *testing.T) {
	t.Parallel()
	b := make([]byte, HeaderSize)
	copy(b[gameIDOffset:], "GALE01")
	binary.BigEndian.PutUint32(b[0x1C:], 0xC2339F3D)
	if _, ok := Identify(b); ok {
		t.Error("Identify accepted a GameCube disc as a Wii one")
	}
}

func TestIdentifyRejectsAShortHeader(t *testing.T) {
	t.Parallel()
	if _, ok := Identify(header("R1ME01", "title")[:HeaderSize-1]); ok {
		t.Error("Identify accepted a header too short to hold the title")
	}
}

func TestDescribeWithoutAHeaderName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		h    Header
		want string
	}{
		{"both", Header{GameID: "R1ME01", Title: "Super Cool Game"}, `"Super Cool Game" (R1ME01)`},
		{"title only", Header{Title: "Super Cool Game"}, `"Super Cool Game"`},
		{"id only", Header{GameID: "R1ME01"}, "R1ME01"},
		{"neither", Header{}, ""},
	} {
		if got := tc.h.Describe(); got != tc.want {
			t.Errorf("%s: Describe = %q; want %q", tc.name, got, tc.want)
		}
	}
}

func TestIdentifyIgnoresMagicAtTheWrongOffset(t *testing.T) {
	t.Parallel()
	b := make([]byte, HeaderSize)
	binary.BigEndian.PutUint32(b[magicOffset+1:], magic)
	if _, ok := Identify(b); ok {
		t.Error("Identify accepted magic at the wrong offset")
	}
}
