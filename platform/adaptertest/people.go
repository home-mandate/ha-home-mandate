// SPDX-License-Identifier: AGPL-3.0-or-later

package adaptertest

import (
	"slices"
	"strings"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The checks of the parts that know the people: Identity, SignIn and Frontend, and of the
// pages behind the platform's interface.

func checkIdentity(e *env) {
	e.running()
	persons, err := get(e, "Identity.Persons", e.parts.Identity.Persons)
	if err != nil {
		e.Fatalf("Persons: %v", err)
	}
	accounts := map[string]platform.Person{}
	for _, p := range persons {
		if err := platform.CheckPerson(p); err != nil {
			e.Errorf("%+v: %v", p, err)
		}
		if _, twice := accounts[p.Subject]; twice {
			e.Errorf("Persons lists %q twice", p.Subject)
		}
		accounts[p.Subject] = p
	}
	if !slices.ContainsFunc(persons, func(p platform.Person) bool { return p.Admin && p.Active && !p.System }) {
		e.Error("Persons has no administrator: nobody could use the gateway")
	}
	household, err := e.household()
	if err != nil {
		e.Fatalf("HouseholdPersons: %v", err)
	}
	if len(household) == 0 {
		e.Error("HouseholdPersons names nobody: nobody could be asked")
	}
	for _, h := range household {
		if err := platform.CheckHouseholdPerson(h); err != nil {
			e.Errorf("%+v: %v", h, err)
		}
		if _, ok := accounts[h.Subject]; !ok {
			e.Errorf("the person %q of the household has no account", h.Subject)
		}
	}
}

func checkSignIn(e *env) {
	parts := e.offers()
	e.offered("SignIn", parts.SignIn != nil, map[string]bool{"SignIn": e.Platform.SignIn != nil, "Person": e.Person != ""})
	e.running()
	first, err := e.signIn("/adaptertest/first")
	if err != nil {
		e.Fatalf("SignIn: %v", err)
	}
	second, err := e.signIn("/adaptertest/second")
	if err != nil {
		e.Fatalf("SignIn for a second callback: %v", err)
	}
	const state = "adaptertest-state"
	if e.signInURL(first, state) == e.signInURL(second, state) {
		e.Error("the sign-ins of two callbacks have the same address: the platform cannot come back to both")
	}
	for _, s := range []platform.SignIn{first, second} {
		code, back := e.Platform.SignIn(e.signInURL(s, state))
		if back != state {
			e.Errorf("the platform comes back with the state %q, want %q", back, state)
		}
		p, err := e.complete(s, code)
		if err != nil {
			e.Fatalf("Complete: %v", err)
		}
		if err := platform.CheckPerson(p); err != nil || p.Subject != e.Person {
			e.Errorf("%+v signed in, want %q: %v", p, e.Person, err)
		}
	}
	for _, code := range []string{"", "no code", "code\r\n", strings.Repeat("c", 1<<16)} {
		if p, err := e.complete(first, code); err == nil {
			e.Errorf("Complete takes a code of %d bytes that the platform never gave, for %+v", len(code), p)
		}
	}
}

func checkFrontend(e *env) {
	parts := e.offers()
	e.offered("Frontend", parts.Frontend != nil, map[string]bool{"Request": e.Request != nil, "Person": e.Person != ""})
	if got, ok := e.user(parts.Frontend, e.Person); !ok || got != e.Person {
		e.Errorf("RequestUser = %q, %v, want %q", got, ok, e.Person)
	}
	for what, subjects := range map[string][]string{
		"nobody": nil, "an empty subject": {""}, "two subjects": {e.Person, e.Person}, "two subjects at once": {e.Person + "," + e.Person},
		"a subject with a space": {e.Person + " x"}, "a subject too long": {strings.Repeat("a", platform.MaxSubjectLength+1)},
	} {
		if got, ok := e.user(parts.Frontend, subjects...); ok {
			e.Errorf("a request that names %s is one of %q", what, got)
		}
	}
}

func checkPage(e *env) {
	page := e.offers().Page
	e.offered("Page", page != nil, nil)
	for _, path := range []string{"", "/requests/0123"} {
		if link := ask(e, "Page", func() string { return page(path) }); link != "" && !platform.ValidLink(link) {
			e.Errorf("the link %q of the page %q is none people can be sent to", link, path)
		}
	}
}
