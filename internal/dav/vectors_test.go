package dav

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/emersion/go-ical"
	"github.com/emersion/go-vcard"

	"davcloud/internal/store"
)

// The vectors in testdata are shared with the web UI; see testdata/README.md.

type icsExpected struct {
	UID   string `json:"uid"`
	Title string `json:"title"`
}

type vcardExpected struct {
	UID   string `json:"uid"`
	FN    string `json:"fn"`
	Email string `json:"email"`
	Tel   string `json:"tel"`
	Note  string `json:"note"`
}

func readVectors(t *testing.T, name string, v any) {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// acceptedUID runs the check every PUT goes through. The store has its own UID
// reader, used to find duplicates, and it has to agree with the parser.
func acceptedUID(t *testing.T, kind Kind, raw []byte) (string, bool) {
	t.Helper()
	uid, err := (&Handler{Kind: kind}).validateItem(raw)
	if err != nil {
		return "", false
	}
	if got := store.ObjectUID(raw); got != uid {
		t.Errorf("store.ObjectUID = %q, the parser reads %q", got, uid)
	}
	return uid, true
}

func TestICSVectors(t *testing.T) {
	var vectors []struct {
		Name     string       `json:"name"`
		ICS      []string     `json:"ics"`
		Expected *icsExpected `json:"expected"`
	}
	readVectors(t, "ics-vectors.json", &vectors)
	for _, v := range vectors {
		t.Run(v.Name, func(t *testing.T) {
			raw := []byte(strings.Join(v.ICS, "\r\n") + "\r\n")
			var got *icsExpected
			if uid, ok := acceptedUID(t, KindCalendar, raw); ok {
				cal, err := ical.NewDecoder(bytes.NewReader(raw)).Decode()
				if err != nil {
					t.Fatal(err)
				}
				title, err := cal.Events()[0].Props.Text(ical.PropSummary)
				if err != nil {
					t.Fatal(err)
				}
				got = &icsExpected{UID: uid, Title: title}
			}
			if !reflect.DeepEqual(got, v.Expected) {
				t.Errorf("got %+v, want %+v", got, v.Expected)
			}
		})
	}
}

func TestVCardVectors(t *testing.T) {
	var vectors []struct {
		Name     string         `json:"name"`
		VCard    []string       `json:"vcard"`
		Expected *vcardExpected `json:"expected"`
		Server   *struct {
			Expected *vcardExpected `json:"expected"`
		} `json:"server"`
	}
	readVectors(t, "vcard-vectors.json", &vectors)
	for _, v := range vectors {
		t.Run(v.Name, func(t *testing.T) {
			raw := []byte(strings.Join(v.VCard, "\r\n") + "\r\n")
			var got *vcardExpected
			if uid, ok := acceptedUID(t, KindAddressBook, raw); ok {
				card, err := vcard.NewDecoder(bytes.NewReader(raw)).Decode()
				if err != nil {
					t.Fatal(err)
				}
				got = &vcardExpected{
					UID:   uid,
					FN:    card.Value(vcard.FieldFormattedName),
					Email: card.Value(vcard.FieldEmail),
					Tel:   card.Value(vcard.FieldTelephone),
					Note:  card.Value(vcard.FieldNote),
				}
			}
			want := v.Expected
			if v.Server != nil {
				want = v.Server.Expected
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}
