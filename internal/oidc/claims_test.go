package oidc

import (
	"reflect"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

func TestClaimsAudience(t *testing.T) {
	for _, aud := range []any{"skymail", []any{"account", "skymail"}} {
		c := newClaims(jwt.MapClaims{"aud": aud})
		if !c.HasAudience("skymail") || c.HasAudience("core") {
			t.Fatalf("aud %v: %+v", aud, c.Audience)
		}
	}
	if newClaims(jwt.MapClaims{}).HasAudience("skymail") {
		t.Fatal("no aud names skymail")
	}
}

func TestClaimsServiceAccount(t *testing.T) {
	cases := []struct {
		claims jwt.MapClaims
		want   bool
	}{
		{jwt.MapClaims{"azp": "forms", "client_id": "forms"}, true},
		{jwt.MapClaims{"azp": "skymail"}, false},
		{jwt.MapClaims{"azp": "skymail", "client_id": "forms"}, false},
		{jwt.MapClaims{"client_id": "forms"}, false},
		{jwt.MapClaims{"azp": "", "client_id": ""}, false},
	}
	for _, tc := range cases {
		if got := newClaims(tc.claims).ServiceAccount(); got != tc.want {
			t.Fatalf("%v: %v", tc.claims, got)
		}
	}
}

func TestClaimsClientRoles(t *testing.T) {
	c := newClaims(jwt.MapClaims{
		"resource_access": map[string]any{
			"skymail": map[string]any{"roles": []any{"skymail:use", "", "skymail:manage", "skymail:use", 7}},
			"core":    map[string]any{"roles": []any{"admin"}},
		},
		"realm_access": map[string]any{"roles": []any{"skymail:read"}},
	})
	if got := c.ClientRoles("skymail"); !reflect.DeepEqual(got, []string{"skymail:use", "skymail:manage"}) {
		t.Fatalf("roles %v", got)
	}
	if got := c.ClientRoles("skynotify"); got == nil || len(got) != 0 {
		t.Fatalf("another client's roles %v", got)
	}
	if got := newClaims(jwt.MapClaims{"resource_access": "x"}).ClientRoles("skymail"); len(got) != 0 {
		t.Fatalf("a bad resource_access %v", got)
	}
}

func TestClaimsGroups(t *testing.T) {
	cases := []struct {
		claims  jwt.MapClaims
		want    []string
		overage bool
	}{
		{jwt.MapClaims{"groups": []any{"/YK", "", "/DK"}}, []string{"/YK", "/DK"}, false},
		{jwt.MapClaims{"group": []any{"/YK"}}, []string{"/YK"}, false},
		{jwt.MapClaims{"groups": "/YK,/DK /Ekip"}, []string{"/YK", "/DK", "/Ekip"}, false},
		{jwt.MapClaims{"groups": "  "}, nil, false},
		{jwt.MapClaims{}, nil, false},
		// The overage marker: the list next to it is not the whole list.
		{jwt.MapClaims{"groups": []any{"/YK"}, "_claim_names": map[string]any{"groups": "src1"}}, nil, true},
	}
	for _, tc := range cases {
		c := newClaims(tc.claims)
		if got := c.Groups(); !reflect.DeepEqual(got, tc.want) && !(len(got) == 0 && len(tc.want) == 0) {
			t.Fatalf("%v: groups %v", tc.claims, got)
		}
		if c.GroupOverage() != tc.overage {
			t.Fatalf("%v: overage %v", tc.claims, c.GroupOverage())
		}
	}
}

func TestClaimsNamesAndFlags(t *testing.T) {
	c := newClaims(jwt.MapClaims{"name": " Ayşe Yılmaz ", "given_name": "X", "email_verified": true, "school_email": 7})
	if c.FullName() != "Ayşe Yılmaz" {
		t.Fatalf("name %q", c.FullName())
	}
	if v, ok := c.Bool("email_verified"); !v || !ok {
		t.Fatal("email_verified")
	}
	if _, ok := c.Bool("missing"); ok {
		t.Fatal("a missing bool")
	}
	if c.String("school_email") != "" {
		t.Fatal("a number is no string")
	}
	if got := newClaims(jwt.MapClaims{"given_name": "Ayşe", "family_name": "Yılmaz"}).FullName(); got != "Ayşe Yılmaz" {
		t.Fatalf("from the parts %q", got)
	}
	if got := newClaims(jwt.MapClaims{"family_name": "Yılmaz"}).FullName(); got != "Yılmaz" {
		t.Fatalf("one part %q", got)
	}
	if got := newClaims(jwt.MapClaims{"preferred_username": "service-account-forms"}).FullName(); got != "" {
		t.Fatalf("a service account %q", got)
	}
}

func TestCanonicalUUID(t *testing.T) {
	for s, want := range map[string]bool{
		"11111111-1111-4111-8111-111111111111":   true,
		"00000000-0000-0000-0000-000000000000":   true,
		"abcdef01-2345-6789-abcd-ef0123456789":   true,
		"ABCDEF01-2345-6789-abcd-ef0123456789":   false,
		"11111111111141118111111111111111":       false,
		"{11111111-1111-4111-8111-111111111111}": false,
		"11111111-1111-4111-8111-11111111111g":   false,
		"":                                       false,
	} {
		if canonicalUUID(s) != want {
			t.Fatalf("%q: %v", s, !want)
		}
	}
}
