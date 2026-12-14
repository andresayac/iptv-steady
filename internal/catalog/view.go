package catalog

import (
	"slices"
	"strings"
	"sync"
)

// Scope is the accounts a user may use. The zero Scope allows every account.
type Scope struct {
	accounts map[string]bool
	key      string
}

// ScopeOf allows the named accounts only; none allows every account.
func ScopeOf(accounts []string) Scope {
	if len(accounts) == 0 {
		return Scope{}
	}
	sorted := slices.Compact(slices.Sorted(slices.Values(accounts)))
	set := make(map[string]bool, len(sorted))
	for _, account := range sorted {
		set[account] = true
	}
	return Scope{accounts: set, key: strings.Join(sorted, "\x00")}
}

// All reports that the scope allows every account.
func (s Scope) All() bool { return s.accounts == nil }

// Allows reports whether the scope allows an account.
func (s Scope) Allows(account string) bool { return s.accounts == nil || s.accounts[account] }

// Key tells scopes apart: two scopes with the same key allow the same accounts.
func (s Scope) Key() string { return s.key }

// CopiesIn returns the title's copies on the scope's accounts, in the catalog's order.
func (t *Title) CopiesIn(s Scope) []Copy {
	if s.All() {
		return t.Copies
	}
	var copies []Copy
	for _, c := range t.Copies {
		if s.Allows(c.Account) {
			copies = append(copies, c)
		}
	}
	return copies
}

// CategoriesIn returns the categories the scope's accounts list the title in, in the title's order.
func (t *Title) CategoriesIn(s Scope) []int64 {
	if s.All() {
		return t.Categories
	}
	var categories []int64
	for _, category := range t.Categories {
		if slices.ContainsFunc(t.Copies, func(c Copy) bool { return c.Category == category && s.Allows(c.Account) }) {
			categories = append(categories, category)
		}
	}
	return categories
}

// SeenIn reports whether the scope shows the title: one of its accounts lists it in a category that is not hidden.
func (t *Title) SeenIn(s Scope) bool {
	return s.All() || slices.ContainsFunc(t.Copies, func(c Copy) bool { return c.Category != 0 && s.Allows(c.Account) })
}

// ExtensionIn is the extension of the copy the scope plays first.
func (t *Title) ExtensionIn(s Scope) string {
	if copies := t.CopiesIn(s); len(copies) > 0 && copies[0].Extension != "" {
		return copies[0].Extension
	}
	return defaultMovieExtension
}

// NameIn is the title's name as the scope shows it: a channel shows the tags of the scope's accounts only.
func (s *Section) NameIn(t *Title, scope Scope) string {
	if scope.All() || t.plain == "" {
		return t.Name
	}
	return tagged(t.plain, t.CopiesIn(scope), s.tags)
}

// lazyView builds a view the first time it is asked for, once, however many ask at the same time.
type lazyView struct {
	once    sync.Once
	scope   Scope
	whole   *Section
	section *Section
}

func (l *lazyView) get() *Section {
	l.once.Do(func() { l.section = l.whole.view(l.scope) })
	return l.section
}

// View returns the section as a scope sees it: the titles its accounts carry, with the numbers everyone sees, in the
// categories its accounts list them in. Each view is built once per catalog, when first asked for.
func (s *Section) View(scope Scope) *Section {
	if scope.All() || !s.scope.All() {
		return s
	}
	found, _ := s.views.LoadOrStore(scope.Key(), &lazyView{scope: scope, whole: s})
	return found.(*lazyView).get()
}

func (s *Section) view(scope Scope) *Section {
	view := &Section{Kind: s.Kind, slim: s.slim, tags: s.tags, scope: scope}
	counts := map[int64]int{}
	for _, t := range s.Titles {
		if !t.SeenIn(scope) {
			continue
		}
		view.Titles = append(view.Titles, t)
		for _, category := range t.CategoriesIn(scope) {
			counts[category]++
		}
	}
	for _, c := range s.Categories {
		if counts[c.ID] > 0 {
			view.Categories = append(view.Categories, &Category{ID: c.ID, Name: c.Name, Count: counts[c.ID]})
		}
	}
	view.prepare()
	return view
}
