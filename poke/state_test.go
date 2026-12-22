package poke

import (
	"math/big"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// TestParseTreasuryStateRejectsWrongShapes is the test that would have caught 2026-09-06, when
// three fields were inserted into get_treasury_state, every index from 5 on moved, and the
// borrower tool - then the only off-chain sender of finish_participation - read a cell where it
// expected a number and cost the protocol a round.
//
// The contract of this function is not "parse the tuple". It is: anything that does not match the
// shape this build was written against must be reported as a failure, never interpreted. A
// failure becomes blind mode, which parses nothing and keeps working.
func TestParseTreasuryStateRejectsWrongShapes(t *testing.T) {
	good := participationsDict(t, map[uint32]*cell.Cell{
		currRound: participationCell(t, StateValidating, currentHash, 0),
	})

	tests := []struct {
		name  string
		tuple []any
		want  string
	}{
		{
			name:  "a tuple shorter than the shape we were written against",
			tuple: stateTuple(good, 0)[:treasuryStateMinFields-1],
			want:  "fewer than",
		},
		{
			name: "participations is not a cell",
			// What an insert looks like from here: a number lands where the dictionary was.
			tuple: stateTuple(big.NewInt(42), 0),
			want:  "not a cell",
		},
		{
			name:  "stopped? is not an integer",
			tuple: replace(stateTuple(good, 0), treasuryStoppedIndex, good),
			want:  "not an integer",
		},
		{
			name:  "stopped? is not a boolean",
			tuple: stateTuple(good, 7),
			want:  "not a boolean",
		},
		{
			name: "participations holds something that is not a participation",
			tuple: stateTuple(participationsDict(t, map[uint32]*cell.Cell{
				currRound: cell.BeginCell().MustStoreUInt(0, 64).EndCell(),
			}), 0),
			want: "participation",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseTreasuryState(tt.tuple)
			if err == nil {
				t.Fatal("a wrong-shaped tuple was interpreted instead of rejected")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %q does not mention %q", err, tt.want)
			}
		})
	}
}

// A longer tuple is expected rather than suspicious: the getter is append-only, so a future
// release adding a field must not push this service into blind mode for no reason.
func TestParseTreasuryStateAcceptsAppendedFields(t *testing.T) {
	tuple := append(stateTuple(participationsDict(t, map[uint32]*cell.Cell{
		currRound: participationCell(t, StateValidating, currentHash, 0),
	}), 0), big.NewInt(1), big.NewInt(2))

	ts, err := parseTreasuryState(tuple)
	if err != nil {
		t.Fatalf("an appended field was treated as a shape change: %v", err)
	}
	if ts.Fields != treasuryStateMinFields+2 {
		t.Fatalf("observed %d fields, want %d", ts.Fields, treasuryStateMinFields+2)
	}
	if got := ts.Participations[currRound].State; got != StateValidating {
		t.Fatalf("round state %v, want validating", got)
	}
}

// An empty participations dictionary is a pool with no rounds in flight, not an error.
func TestParseTreasuryStateAcceptsNoParticipations(t *testing.T) {
	ts, err := parseTreasuryState(stateTuple(nil, 0))
	if err != nil {
		t.Fatalf("an empty participations dictionary was rejected: %v", err)
	}
	if len(ts.Participations) != 0 {
		t.Fatalf("got %d participations, want none", len(ts.Participations))
	}
}

func TestParseTreasuryStateReadsStopped(t *testing.T) {
	for _, tt := range []struct {
		raw  int64
		want bool
	}{{0, false}, {-1, true}, {1, true}} {
		ts, err := parseTreasuryState(stateTuple(nil, tt.raw))
		if err != nil {
			t.Fatalf("stopped? = %d: %v", tt.raw, err)
		}
		if ts.Stopped != tt.want {
			t.Fatalf("stopped? = %d read as %v, want %v", tt.raw, ts.Stopped, tt.want)
		}
	}
}

// ParseParticipation insists the cell is consumed exactly. A field read at the wrong width still
// decodes and still yields a plausible number; the leftover bits are the only thing that says the
// layout has drifted from the contract.
func TestParseParticipationInsistsOnExactConsumption(t *testing.T) {
	short := cell.BeginCell().
		MustStoreUInt(uint64(StateHeld), 4).
		MustStoreUInt(0, 16)
	for i := 0; i < 7; i++ {
		short.MustStoreBoolBit(false)
	}
	short.MustStoreBigCoins(big.NewInt(0)).
		MustStoreBigCoins(big.NewInt(0)).
		MustStoreBigUInt(currentHash, 256).
		MustStoreUInt(65536, 32)
	// stake_held_until missing entirely.
	if _, err := ParseParticipation(short.EndCell()); err == nil {
		t.Fatal("a participation missing its last field was accepted")
	}

	// The same layout with eight bits appended, which is what reading one field too narrow
	// leaves behind.
	long := cell.BeginCell().
		MustStoreUInt(uint64(StateHeld), 4).
		MustStoreUInt(0, 16)
	for i := 0; i < 7; i++ {
		long.MustStoreBoolBit(false)
	}
	longCell := long.
		MustStoreBigCoins(big.NewInt(0)).
		MustStoreBigCoins(big.NewInt(0)).
		MustStoreBigUInt(currentHash, 256).
		MustStoreUInt(65536, 32).
		MustStoreUInt(12, 32).
		MustStoreUInt(0, 8).
		EndCell()
	// The eight bits read as a zero pending_take and the start of a truncated part_rate.
	if _, err := ParseParticipation(longCell); err == nil {
		t.Fatal("a participation with trailing bits was accepted")
	} else if !strings.Contains(err.Error(), "part_rate") {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := ParseParticipation(nil); err == nil {
		t.Fatal("a nil cell was accepted")
	}
}

// The next treasury release appends one Coins field after stake_held_until. A record with it,
// at zero or at a real amount, parses to the same values; anything after that one field, or a
// stray ref, is still not a participation.
func TestParseParticipationAcceptsOneTrailingCoins(t *testing.T) {
	record := func(tail func(b *cell.Builder)) *cell.Cell {
		b := cell.BeginCell().
			MustStoreUInt(uint64(StateHeld), 4).
			MustStoreUInt(3, 16)
		// one non-empty dictionary, so the refs check sees a consumed ref
		b.MustStoreMaybeRef(cell.BeginCell().MustStoreUInt(1, 8).EndCell())
		for i := 1; i < 7; i++ {
			b.MustStoreBoolBit(false)
		}
		b.MustStoreBigCoins(big.NewInt(5)).
			MustStoreBigCoins(big.NewInt(0)).
			MustStoreBigUInt(currentHash, 256).
			MustStoreUInt(65536, 32).
			MustStoreUInt(1795837704, 32)
		tail(b)
		return b.EndCell()
	}
	for _, amount := range []int64{0, 1, 1_190_000_000_000} {
		p, err := ParseParticipation(record(func(b *cell.Builder) { b.MustStoreBigCoins(big.NewInt(amount)) }))
		if err != nil {
			t.Fatalf("trailing coins %d rejected: %v", amount, err)
		}
		if p.State != StateHeld || p.Size != 3 || p.StakeHeldUntil != 1795837704 || p.TotalStaked.Int64() != 5 {
			t.Fatalf("trailing coins %d misread the record: %+v", amount, p)
		}
	}
	if _, err := ParseParticipation(record(func(b *cell.Builder) {
		b.MustStoreBigCoins(big.NewInt(7)).MustStoreUInt(1, 1)
	})); err == nil || !strings.Contains(err.Error(), "part_rate") {
		t.Fatalf("a bit after pending_take (a cut-off tail) was accepted or misreported: %v", err)
	}
	if _, err := ParseParticipation(record(func(b *cell.Builder) {
		b.MustStoreBigCoins(big.NewInt(7)).MustStoreRef(cell.BeginCell().EndCell())
	})); err == nil || !strings.Contains(err.Error(), "refs left unread") {
		t.Fatalf("a stray ref was accepted or misreported: %v", err)
	}
	if _, err := ParseParticipation(record(func(b *cell.Builder) { b.MustStoreUInt(0xf, 4).MustStoreUInt(1, 8) })); err == nil {
		t.Fatal("a truncated trailing coins field was accepted")
	}
}

// The deposit pricing bundle (contract d174614) appends part_rate:uint24, part_w:Coins and
// part_g:Coins after pending_take, and pack_participation always writes them. A record with that
// tail parses to the same values; a truncated tail, a bit after it or a stray ref is still not a
// participation.
func TestParseParticipationAcceptsDepositPricingTail(t *testing.T) {
	record := func(tail func(b *cell.Builder)) *cell.Cell {
		b := cell.BeginCell().
			MustStoreUInt(uint64(StateValidating), 4).
			MustStoreUInt(4, 16)
		b.MustStoreMaybeRef(cell.BeginCell().MustStoreUInt(1, 8).EndCell())
		for i := 1; i < 7; i++ {
			b.MustStoreBoolBit(false)
		}
		b.MustStoreBigCoins(big.NewInt(9)).
			MustStoreBigCoins(big.NewInt(0)).
			MustStoreBigUInt(currentHash, 256).
			MustStoreUInt(65536, 32).
			MustStoreUInt(1797213960, 32).
			MustStoreBigCoins(big.NewInt(1_190_000_000_000))
		tail(b)
		return b.EndCell()
	}
	full := func(rate uint64, w, g int64) func(b *cell.Builder) {
		return func(b *cell.Builder) {
			b.MustStoreUInt(rate, 24).MustStoreBigCoins(big.NewInt(w)).MustStoreBigCoins(big.NewInt(g))
		}
	}
	for _, tc := range []struct {
		rate uint64
		w, g int64
	}{{0, 0, 0}, {1_200_000, 2_040_000_000_000_000, 2_400_000_000_000}, {1<<24 - 1, 1, 1}} {
		p, err := ParseParticipation(record(full(tc.rate, tc.w, tc.g)))
		if err != nil {
			t.Fatalf("tail %+v rejected: %v", tc, err)
		}
		if p.State != StateValidating || p.Size != 4 || p.StakeHeldUntil != 1797213960 || p.TotalStaked.Int64() != 9 {
			t.Fatalf("tail %+v misread the record: %+v", tc, p)
		}
	}
	if _, err := ParseParticipation(record(func(b *cell.Builder) {
		full(5, 6, 7)(b)
		b.MustStoreUInt(1, 1)
	})); err == nil || !strings.Contains(err.Error(), "reference_yield") {
		t.Fatalf("a bit after the tail was accepted or misreported: %v", err)
	}
	if _, err := ParseParticipation(record(func(b *cell.Builder) {
		full(5, 6, 7)(b)
		b.MustStoreRef(cell.BeginCell().EndCell())
	})); err == nil || !strings.Contains(err.Error(), "refs left unread") {
		t.Fatalf("a stray ref after the tail was accepted or misreported: %v", err)
	}
	if _, err := ParseParticipation(record(func(b *cell.Builder) { b.MustStoreUInt(5, 24) })); err == nil {
		t.Fatal("a tail without part_w and part_g was accepted")
	}
	if _, err := ParseParticipation(record(func(b *cell.Builder) {
		b.MustStoreUInt(5, 24).MustStoreBigCoins(big.NewInt(6))
	})); err == nil {
		t.Fatal("a tail without part_g was accepted")
	}
}

func TestParseTimesPinsItsLength(t *testing.T) {
	if _, err := parseTimes(timesTuple(1, 2, 3, 4, 5, 6)[:5]); err == nil {
		t.Fatal("a short get_times answer was accepted")
	}
	if _, err := parseTimes(append(timesTuple(1, 2, 3, 4, 5, 6), big.NewInt(7))); err == nil {
		t.Fatal("a long get_times answer was accepted")
	}
	times, err := parseTimes(timesTuple(currRound, electionAt, electionAt+600, nextRound, nextRound+65536, 32768))
	if err != nil {
		t.Fatalf("a correct get_times answer was rejected: %v", err)
	}
	if times.ParticipateSince != electionAt || times.StakeHeldFor != 32768 {
		t.Fatalf("misread get_times: %+v", times)
	}
}

func replace(tuple []any, index int, with any) []any {
	out := make([]any, len(tuple))
	copy(out, tuple)
	out[index] = with
	return out
}

// A rejected tuple must still report its observed length. That number is what an operator is told
// to compare against the expected one when PokerBlindMode fires, so it has to survive the
// rejection that caused the alert.
func TestParseTreasuryStateReportsLengthEvenWhenRejected(t *testing.T) {
	short := stateTuple(nil, 0)[:treasuryStateMinFields-3]
	ts, err := parseTreasuryState(short)
	if err == nil {
		t.Fatal("a short tuple was accepted")
	}
	if ts.Fields != treasuryStateMinFields-3 {
		t.Fatalf("observed length %d was lost on rejection, want %d", ts.Fields, treasuryStateMinFields-3)
	}
}

// The release after the deposit pricing bundle appends reference_yield:uint64 after part_g. A record
// with it parses to the same values as one without; a cut-off field, a bit after it or a stray ref is
// still not a participation.
func TestParseParticipationAcceptsReferenceYieldTail(t *testing.T) {
	record := func(tail func(b *cell.Builder)) *cell.Cell {
		b := cell.BeginCell().
			MustStoreUInt(uint64(StateValidating), 4).
			MustStoreUInt(4, 16)
		b.MustStoreMaybeRef(cell.BeginCell().MustStoreUInt(1, 8).EndCell())
		for i := 1; i < 7; i++ {
			b.MustStoreBoolBit(false)
		}
		b.MustStoreBigCoins(big.NewInt(9)).
			MustStoreBigCoins(big.NewInt(0)).
			MustStoreBigUInt(currentHash, 256).
			MustStoreUInt(65536, 32).
			MustStoreUInt(1797213960, 32).
			MustStoreBigCoins(big.NewInt(1_190_000_000_000)).
			MustStoreUInt(1_200_000, 24).
			MustStoreBigCoins(big.NewInt(2_040_000_000_000_000)).
			MustStoreBigCoins(big.NewInt(2_400_000_000_000))
		tail(b)
		return b.EndCell()
	}
	for _, referenceYield := range []uint64{0, 1, 1<<64 - 1} {
		with, err := ParseParticipation(record(func(b *cell.Builder) { b.MustStoreUInt(referenceYield, 64) }))
		if err != nil {
			t.Fatalf("reference_yield %d rejected: %v", referenceYield, err)
		}
		without, err := ParseParticipation(record(func(b *cell.Builder) {}))
		if err != nil {
			t.Fatalf("record without reference_yield rejected: %v", err)
		}
		if with.State != StateValidating || with.Size != 4 || with.StakeHeldUntil != 1797213960 || with.TotalStaked.Int64() != 9 {
			t.Fatalf("reference_yield %d misread the record: %+v", referenceYield, with)
		}
		if with.State != without.State || with.Size != without.Size || with.StakeHeldUntil != without.StakeHeldUntil {
			t.Fatalf("reference_yield %d changed the values read: %+v against %+v", referenceYield, with, without)
		}
	}
	if _, err := ParseParticipation(record(func(b *cell.Builder) { b.MustStoreUInt(7, 32) })); err == nil || !strings.Contains(err.Error(), "reference_yield") {
		t.Fatalf("a cut-off reference_yield was accepted or misreported: %v", err)
	}
	if _, err := ParseParticipation(record(func(b *cell.Builder) { b.MustStoreUInt(7, 64).MustStoreUInt(1, 1) })); err == nil || !strings.Contains(err.Error(), "bits left unread") {
		t.Fatalf("a bit after reference_yield was accepted or misreported: %v", err)
	}
	if _, err := ParseParticipation(record(func(b *cell.Builder) { b.MustStoreUInt(7, 64).MustStoreRef(cell.BeginCell().EndCell()) })); err == nil || !strings.Contains(err.Error(), "refs left unread") {
		t.Fatalf("a stray ref after reference_yield was accepted or misreported: %v", err)
	}
}
