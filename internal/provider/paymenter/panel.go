package paymenter

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/provider"
)

// Panel is the part of a Paymenter site that shops with their own order page share: login, session check and calls to
// Livewire components. It embeds nothing about products.
type Panel struct{ p *Provider }

// NewPanel creates a Panel; currency is used for amounts without a currency of their own.
func NewPanel(baseURL, currency string) Panel {
	return Panel{&Provider{baseURL: strings.TrimRight(baseURL, "/"), currency: currency}}
}

// Authenticator exposes the login of the panel.
func (panel Panel) Authenticator() provider.Authenticator { return panel.p }

// SessionChecker exposes the session check of the panel.
func (panel Panel) SessionChecker() provider.SessionChecker { return panel.p }

// Component is one Livewire component on a page that needs a login. Call moves it to the state the server returned.
type Component struct {
	Doc      *goquery.Document
	page     livewirePage
	snapshot string
}

// Open loads a page and finds the component with the given name; ok is false when the page has no such component.
func (panel Panel) Open(ctx context.Context, env provider.Env, path, name string) (component *Component, ok bool, err error) {
	loaded, err := panel.p.getAuthed(ctx, env, path)
	if err != nil {
		return nil, false, err
	}
	snapshot := componentSnapshot(loaded.doc, name)
	if snapshot == "" {
		return nil, false, nil
	}
	return &Component{Doc: loaded.doc, page: panel.p.livewirePageOf(env, loaded.doc, loaded.resp.Body, loaded.resp.URL), snapshot: snapshot}, true, nil
}

// Data decodes the public properties of the component.
func (c *Component) Data(out any) error {
	var snap struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(c.snapshot), &snap); err != nil {
		return err
	}
	return json.Unmarshal(snap.Data, out)
}

// Outcome of a Call: where the site redirected to, or why it refused.
type Outcome struct {
	Redirect string
	Error    string
}

// Call sets properties and then runs one method without parameters.
func (c *Component) Call(ctx context.Context, updates map[string]any, method string) (Outcome, error) {
	result, err := c.page.update(ctx, c.snapshot, updates, []livewireCall{{Method: method, Params: []any{}}})
	if err != nil {
		return Outcome{}, err
	}
	c.snapshot = result.snapshot
	return Outcome{Redirect: result.redirect, Error: result.errorText()}, nil
}
