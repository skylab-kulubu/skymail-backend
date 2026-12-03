package addresses

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestValidate(t *testing.T) {
	for _, ok := range []string{
		"kagan.kivanc@yildizskylab.com", "ali.veli2@yildizskylab.com", "ayse-nur.kaya@yildizskylab.com", "x@yildizskylab.com",
	} {
		if err := Validate(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "kagan.kivanc", "kagan.kivanc@gmail.com", "kagan.kivanc@yildizskylab.com.tr", "Kagan.Kivanc@yildizskylab.com",
		".kagan@yildizskylab.com", "kagan.@yildizskylab.com", "kagan..kivanc@yildizskylab.com", "kağan.kıvanç@yildizskylab.com",
		"a b@yildizskylab.com", "a@b@yildizskylab.com", "kagan_kivanc@yildizskylab.com",
		string(make([]byte, 65)) + "@yildizskylab.com",
	} {
		if err := Validate(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v, want address.invalid", bad, err)
		}
	}
	long := ""
	for len(long) < 64 {
		long += "a"
	}
	if err := Validate(long + "@yildizskylab.com"); err != nil {
		t.Errorf("64 before the @: %v", err)
	}
	if err := Validate(long + "a@yildizskylab.com"); !errors.Is(err, ErrInvalid) {
		t.Errorf("65 before the @: %v", err)
	}
	for _, local := range Reserved {
		if err := Validate(local + "@yildizskylab.com"); !errors.Is(err, ErrReserved) {
			t.Errorf("%s: %v, want address.reserved", local, err)
		}
	}
}

func TestNormalize(t *testing.T) {
	if got := Normalize("  Kagan.Kivanc@YildizSkyLab.com "); got != "kagan.kivanc@yildizskylab.com" {
		t.Fatal(got)
	}
}

func TestSuggestions(t *testing.T) {
	for _, tc := range []struct {
		given, family string
		want          []string
	}{
		{"Kağan", "Kıvanç", []string{"kagan.kivanc@yildizskylab.com"}},
		{"İSMAİL", "ÇAĞLAR", []string{"ismail.caglar@yildizskylab.com"}},
		{"Işıl", "Öztürk", []string{"isil.ozturk@yildizskylab.com"}},
		{"Ayşe Nur", "Şahin", []string{"ayse.nur.sahin@yildizskylab.com", "ayse.sahin@yildizskylab.com", "aysenur.sahin@yildizskylab.com"}},
		{"Ali", "Yılmaz-Kaya", []string{"ali.yilmaz.kaya@yildizskylab.com", "ali.kaya@yildizskylab.com", "ali.yilmazkaya@yildizskylab.com"}},
		{"Seán", "O'Brien", []string{"sean.obrien@yildizskylab.com"}},
		{"  Ümit  ", "  Güneş ", []string{"umit.gunes@yildizskylab.com"}},
		{"", "Kaya", nil},
		{"Ali", "!!!", nil},
		{"日本", "Kaya", nil},
	} {
		got := Suggestions(tc.given, tc.family)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%q %q: %v, want %v", tc.given, tc.family, got, tc.want)
		}
		for _, address := range got {
			if err := Validate(address); err != nil {
				t.Errorf("%s suggested but invalid: %v", address, err)
			}
		}
	}
}

func TestAssignment(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	owner, other := "owner", "other"
	later := now.Add(time.Hour)
	earlier := now.Add(-time.Hour)
	row := func(state string, quarantine *time.Time, removal bool) *Address {
		a := &Address{State: state, OwnerSub: &owner, QuarantineUntil: quarantine}
		if removal {
			a.RemovalRequestedAt = &earlier
		}
		return a
	}
	for _, tc := range []struct {
		name  string
		row   *Address
		who   string
		state string
		err   error
	}{
		{"new", nil, other, StatePending, nil},
		{"pending", row(StatePending, nil, false), other, "", ErrTaken},
		{"active, same person", row(StateActive, nil, false), owner, "", ErrTaken},
		{"released, quarantine running, someone else", row(StateReleased, &later, false), other, "", ErrQuarantined},
		{"released, quarantine running, same person", row(StateReleased, &later, false), owner, StateActive, nil},
		{"released, quarantine over before the nightly job", row(StateReleased, &earlier, false), other, StateActive, nil},
		{"released, removal asked", row(StateReleased, &later, true), owner, StatePending, nil},
		{"available", row(StateAvailable, &earlier, false), other, StateActive, nil},
		{"available, removal asked", row(StateAvailable, &earlier, true), other, StatePending, nil},
		{"removed, quarantine running, someone else", row(StateRemoved, &later, true), other, "", ErrQuarantined},
		{"removed, quarantine running, same person", row(StateRemoved, &later, true), owner, StatePending, nil},
		{"removed, quarantine over", row(StateRemoved, &earlier, true), other, StatePending, nil},
		{"removed, never quarantined", row(StateRemoved, nil, true), other, StatePending, nil},
	} {
		state, err := assignment(tc.row, tc.who, now)
		if state != tc.state || !errors.Is(err, tc.err) {
			t.Errorf("%s: %q %v, want %q %v", tc.name, state, err, tc.state, tc.err)
		}
	}
}

func TestQuarantineEnd(t *testing.T) {
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	if got := QuarantineEnd(at); !got.Equal(time.Date(2027, 12, 3, 12, 0, 0, 0, time.UTC)) {
		t.Fatal(got)
	}
}
