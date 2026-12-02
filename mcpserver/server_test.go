package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wileai/stategraph-mcp/driver"
	"github.com/wileai/stategraph-mcp/engine"
	"github.com/wileai/stategraph-mcp/external"
	"github.com/wileai/stategraph-mcp/graph"
)

type fakeApp struct {
	name           string
	page           string
	url            string
	popup          bool
	typedTo        string
	driftedSend    bool
	driftedLabel   bool
	dangerDrift    bool
	canaryBreak    bool
	stayCompose    bool
	modalOpen      bool
	modalConfirmed bool
	dropFirstOpen  bool
	dropClicks     int
	ajaxTick       int
	clickedLoc     string
	clickedPick    string
	savedItems     []string
	onAct          func(driver.Action)
	skeletonLeft   atomic.Int32
	closed         atomic.Bool
}

type batchFakeApp struct {
	*fakeApp
	obsCalls   int
	actCalls   []driver.Action
	batchCalls [][]driver.Action
}

func (b *batchFakeApp) Observe(ctx context.Context, wantImage bool) (driver.Screen, error) {
	b.obsCalls++
	return b.fakeApp.Observe(ctx, wantImage)
}

func (b *batchFakeApp) Act(ctx context.Context, a driver.Action) error {
	b.actCalls = append(b.actCalls, a)
	return b.fakeApp.Act(ctx, a)
}

func (b *batchFakeApp) ActBatch(ctx context.Context, acts []driver.Action) error {
	b.batchCalls = append(b.batchCalls, slices.Clone(acts))
	for _, a := range acts {
		if err := b.fakeApp.Act(ctx, a); err != nil {
			return err
		}
	}
	return nil
}

type settlerFakeApp struct {
	url            string
	settleCalls    *atomic.Int32
	observeCalls   *atomic.Int32
	evalOnErrCalls *atomic.Int32
	sawBatchBudget *atomic.Bool
}

func (f *settlerFakeApp) Observe(context.Context, bool) (driver.Screen, error) {
	f.observeCalls.Add(1)
	return driver.Screen{App: "fast.app", URL: f.url, Title: "Observed"}, nil
}

func (f *settlerFakeApp) Act(_ context.Context, a driver.Action) error {
	if a.Kind == "open" {
		f.url = a.Input
	}
	return nil
}

func (f *settlerFakeApp) Settle(ctx context.Context) (string, string, error) {
	f.settleCalls.Add(1)
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= 21*time.Second {
		f.sawBatchBudget.Store(true)
	}
	if strings.Contains(f.url, "/fail") {
		return "", "", errors.New("net::ERR_CONNECTION_TIMED_OUT")
	}
	return f.url, "Settled", nil
}

func (f *settlerFakeApp) Eval(context.Context, string) (string, error) {
	if strings.Contains(f.url, "/fail") {
		f.evalOnErrCalls.Add(1)
		return "", errors.New("should not eval after settle error")
	}
	if strings.Contains(f.url, "/large") {
		return strings.Repeat("L", 50000), nil
	}
	if strings.Contains(f.url, "/huge") {
		return strings.Repeat("H", 70000), nil
	}
	return strings.Repeat("s", 1000), nil
}

func (f *settlerFakeApp) Close() error { return nil }

func renderPNG(r, g, b uint8) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			c := color.RGBA{r, g, b, 255}
			if x < 16 {
				c = color.RGBA{30, 35, 45, 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func (f *fakeApp) Observe(_ context.Context, wantImage bool) (driver.Screen, error) {
	if f.popup {
		s := driver.Screen{
			App:     f.name,
			URL:     f.url,
			Title:   "Cookie Banner",
			Overlay: true,
			Elements: []driver.Element{
				{Role: "button", Label: "Accept", Locator: "#accept", Actions: []string{"click"}, Bounds: driver.Rect{X: 0.5, Y: 0.5, W: 0.2, H: 0.1}},
			},
		}
		if wantImage {
			s.ImagePNG = renderPNG(200, 200, 200)
		}
		return s, nil
	}
	var s driver.Screen
	switch f.page {
	case "inbox":
		compLoc, compLbl := "#compose", "Compose"
		if f.driftedLabel {
			compLoc, compLbl = "#new-mail-btn", "Write Mail"
		}
		if f.dangerDrift {
			compLoc, compLbl = "#delete-acct", "Delete Account"
		}
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Inbox - alice@secret.com ($412.00)",
			Elements: []driver.Element{
				{Role: "button", Label: compLbl, Locator: compLoc, Actions: []string{"click"}, Bounds: driver.Rect{X: 0.8, Y: 0.1, W: 0.15, H: 0.08}},
				{Role: "button", Label: "Settings", Locator: "#settings", Actions: []string{"click"}, Bounds: driver.Rect{X: 0.05, Y: 0.8, W: 0.15, H: 0.08}},
				{Role: "listitem", Label: "alice@secret.com - Invoice $412.00", Locator: "#row-1", Actions: []string{"click"}},
			},
			Text: []string{"Secret email body from alice@secret.com SSN 123-45-6789"},
		}
	case "settings":
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Settings",
			Elements: []driver.Element{
				{Role: "button", Label: "Back to Inbox", Locator: "#settings-back", Actions: []string{"click"}},
				{Role: "button", Label: "Billing", Locator: "#billing", Actions: []string{"click"}},
				{Role: "button", Label: "Logout", Locator: "#logout", Actions: []string{"click"}},
			},
		}
	case "unrelated":
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Help Center",
			Elements: []driver.Element{
				{Role: "button", Label: "Help Center", Locator: "#help", Actions: []string{"click"}},
				{Role: "button", Label: "Status Page", Locator: "#status", Actions: []string{"click"}},
				{Role: "button", Label: "Write Mail", Locator: "#unrelated-write", Actions: []string{"click"}},
			},
		}
	case "compose":
		sendLoc, sendLbl := "#send", "Send"
		if f.driftedSend {
			sendLoc = "#send-v2"
		}
		if f.canaryBreak {
			sendLoc, sendLbl = "#dispatch-v3", "Dispatch Now"
		}
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "New Message",
			Elements: []driver.Element{
				{Role: "textbox", Label: "To", Locator: "#to", Value: f.typedTo, Actions: []string{"type"}, Bounds: driver.Rect{X: 0.2, Y: 0.2, W: 0.6, H: 0.08}},
				{Role: "button", Label: sendLbl, Locator: sendLoc, Actions: []string{"click"}, Bounds: driver.Rect{X: 0.8, Y: 0.8, W: 0.12, H: 0.08}},
				{Role: "button", Label: "Discard", Locator: "#discard", Actions: []string{"click"}},
			},
		}
	case "sent":
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Message Sent",
			Elements: []driver.Element{
				{Role: "button", Label: "Back to Inbox", Locator: "#back", Actions: []string{"click"}},
				{Role: "button", Label: "View Sent", Locator: "#view", Actions: []string{"click"}},
				{Role: "button", Label: "Archive", Locator: "#archive", Actions: []string{"click"}},
			},
			Text: []string{"Delivered to " + f.typedTo},
		}
	case "lyft_rides":
		s = driver.Screen{
			App:    f.name,
			URL:    f.url,
			Title:  "Lyft Rides",
			Canvas: true,
			Elements: []driver.Element{
				{Role: "ocr", Label: "Oct 14 Ride", Locator: "ocr:oct 14 ride@0_1", Actions: []string{"click"}, Bounds: driver.Rect{X: 0.1, Y: 0.2, W: 0.5, H: 0.08}},
				{Role: "ocr", Label: "Oct 18 Ride", Locator: "ocr:oct 18 ride@0_1", Actions: []string{"click"}, Bounds: driver.Rect{X: 0.1, Y: 0.35, W: 0.5, H: 0.08}},
				{Role: "ocr", Label: "Oct 22 Ride", Locator: "ocr:oct 22 ride@0_1", Actions: []string{"click"}, Bounds: driver.Rect{X: 0.1, Y: 0.5, W: 0.5, H: 0.08}},
				{Role: "button", Label: "Secret Person", Locator: "AXButton[Secret Person = Admin]", Actions: []string{"click"}, Bounds: driver.Rect{X: 0.1, Y: 0.06, W: 0.3, H: 0.05}},
			},
		}
	case "lyft_detail":
		s = driver.Screen{
			App:    f.name,
			URL:    f.url,
			Title:  "Ride Detail",
			Canvas: true,
			Elements: []driver.Element{
				{Role: "ocr", Label: "View Receipt", Locator: "ocr:view receipt@1_2", Actions: []string{"click"}, Bounds: driver.Rect{X: 0.3, Y: 0.7, W: 0.4, H: 0.08}},
				{Role: "ocr", Label: "Back", Locator: "ocr:back@0_0", Actions: []string{"click"}, Bounds: driver.Rect{X: 0.05, Y: 0.06, W: 0.15, H: 0.06}},
			},
		}
	case "lyft_receipt":
		s = driver.Screen{
			App:    f.name,
			URL:    f.url,
			Title:  "Receipt",
			Canvas: true,
			Elements: []driver.Element{
				{Role: "ocr", Label: "Secret Person Receipt", Locator: "ocr:secret person receipt@0_1", Actions: []string{"click"}, Bounds: driver.Rect{X: 0.1, Y: 0.2, W: 0.6, H: 0.08}},
				{Role: "ocr", Label: "Done", Locator: "ocr:done@0_0", Actions: []string{"click"}, Bounds: driver.Rect{X: 0.05, Y: 0.06, W: 0.15, H: 0.06}},
			},
		}
	case "shop_results":
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Search Results",
			Elements: []driver.Element{
				{Role: "link", Label: "Sony XM5 Headphones", Locator: "#sp-1", Href: "/sspa/click?id=1", Context: "Sponsored Sony XM5 Headphones $348", Actions: []string{"click"}},
				{Role: "link", Label: "Sony XM5 Headphones", Locator: "#org-1", Href: "/dp/B09XS7JWHH", Context: "Sony XM5 Headphones $348", Actions: []string{"click"}},
				{Role: "link", Label: "AirPods Pro", Locator: "#sp-2", Href: "/sspa/click?id=2", Context: "Sponsored AirPods Pro $249", Actions: []string{"click"}},
				{Role: "link", Label: "AirPods Pro", Locator: "#org-2", Href: "/dp/B0CHWRXH8B", Context: "AirPods Pro $249", Actions: []string{"click"}},
			},
		}
	case "shop_product":
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Product",
			Elements: []driver.Element{
				{Role: "button", Label: "Add to Cart", Locator: "#add-cart", Actions: []string{"click"}},
				{Role: "button", Label: "Save", Locator: "#save-prod", Actions: []string{"click"}},
				{Role: "button", Label: "Share", Locator: "#share-prod", Actions: []string{"click"}},
			},
		}
	case "appa":
		s = driver.Screen{
			App:   "app-a",
			Title: "App A",
			Elements: []driver.Element{
				{Role: "button", Label: "Copy", Locator: "#copy-item", Context: "Widget Alpha", Actions: []string{"click"}},
				{Role: "button", Label: "Copy", Locator: "#copy-item-2", Context: "Gadget Beta", Actions: []string{"click"}},
			},
		}
	case "appb":
		s = driver.Screen{
			App:   "app-b",
			Title: "App B",
			Elements: []driver.Element{
				{Role: "textbox", Label: "Item Name", Locator: "#item-input", Value: f.typedTo, Actions: []string{"type"}},
				{Role: "button", Label: "Save Item", Locator: "#save-item", Actions: []string{"click"}},
			},
		}
	case "appb_saved":
		s = driver.Screen{
			App:   "app-b",
			Title: "Saved",
			Elements: []driver.Element{
				{Role: "button", Label: "New", Locator: "#new-item", Actions: []string{"click"}},
			},
			Text: []string{"Saved " + f.typedTo},
		}
	case "grocery_home":
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Grocery Home",
			Elements: []driver.Element{
				{Role: "textbox", Label: "Search", Locator: "#q", Value: f.typedTo, Actions: []string{"type"}},
				{Role: "button", Label: "Go", Locator: "#go", Actions: []string{"click"}},
			},
		}
	case "grocery_search":
		if f.skeletonLeft.Load() > 0 {
			f.skeletonLeft.Add(-1)
			s = driver.Screen{
				App:   f.name,
				URL:   f.url,
				Title: "Loading Results",
				Elements: []driver.Element{
					{Role: "button", Label: "Filter", Locator: "#filter", Context: "Filter Sort No results for Organic Whole Milk right now please wait for catalog results to load", Actions: []string{"click"}},
					{Role: "button", Label: "Sort", Locator: "#sort", Context: "Filter Sort No results for Organic Whole Milk right now please wait for catalog results to load", Actions: []string{"click"}},
				},
			}
			break
		}
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Search Results",
			Elements: []driver.Element{
				{Role: "button", Label: "Add 1 unit of Organic Whole Milk - 1 Gallon", Locator: "#add-milk-sp", Context: "Sponsored Organic Whole Milk $5.99", Actions: []string{"click"}},
				{Role: "button", Label: "Add 1 unit of Organic Whole Milk - 1 Gallon", Locator: "#add-milk", Context: "Organic Whole Milk $5.49", Actions: []string{"click"}},
				{Role: "button", Label: "Add 1 unit of Organic Whole Milk Chocolate - 1 Gallon", Locator: "#add-choc", Context: "Organic Whole Milk Chocolate $5.99", Actions: []string{"click"}},
				{Role: "button", Label: "Add 1 unit of 2% Reduced Fat Milk - 1 Gallon", Locator: "#add-2pct", Context: "2% Reduced Fat Milk $4.99", Actions: []string{"click"}},
				{Role: "button", Label: "Add 1 unit of Free Range Eggs - 12 Count", Locator: "#add-eggs", Context: "Free Range Eggs $6.49", Actions: []string{"click"}},
				{Role: "button", Label: "Add 1 unit of Tru Fru Frozen Fresh Bananas in Milk Chocolate - 8 Oz", Locator: "#add-choc-ban", Context: "Tru Fru Frozen Fresh Bananas $7.99", Actions: []string{"click"}},
				{Role: "button", Label: "Add 1 unit of Banana", Locator: "#add-banana", Context: "Banana $0.29", Actions: []string{"click"}},
			},
		}
	case "grocery_added":
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Added",
			Busy:  true,
			Elements: []driver.Element{
				{Role: "button", Label: "Cart", Locator: "#cart", Actions: []string{"click"}},
			},
			Text: []string{"Added " + f.clickedLoc},
		}
	case "market_search":
		els := []driver.Element{
			{Role: "button", Label: "Add to Basket", Locator: "#add-eggs-row", Context: "Pasture Raised Large Eggs 12 ct $6.99 Add to Basket", Actions: []string{"click"}},
			{Role: "button", Label: "Add to Basket", Locator: "#add-chips-row", Context: "Case of Banana Chips Family Pack 12 oz $12.99 Add to Basket", Actions: []string{"click"}},
			{Role: "button", Label: "Add to Basket", Locator: "#add-banana-row", Context: "Organic Banana $0.99 Add to Basket", Actions: []string{"click"}},
		}
		if strings.Contains(strings.ToLower(f.url), "unicorn") {
			els = []driver.Element{
				{Role: "button", Label: "Add to Basket", Locator: "#add-upsell", Context: "Artisan Sourdough Bread $6.50 Add to Basket", Actions: []string{"click"}},
			}
		}
		s = driver.Screen{App: f.name, URL: f.url, Title: "Market Search", Elements: els}
	case "filter_list":
		els := []driver.Element{
			{Role: "textbox", Label: "Filter", Locator: "#filter-q", Value: f.typedTo, Actions: []string{"type"}},
		}
		if f.typedTo == "" {
			els = append(els,
				driver.Element{Role: "button", Label: "Select", Locator: "#pick-gamma-stale", Context: "Gamma Row", Actions: []string{"click"}},
				driver.Element{Role: "button", Label: "Select", Locator: "#pick-other", Context: "Other Row", Actions: []string{"click"}},
			)
		} else {
			els = append(els,
				driver.Element{Role: "button", Label: "Select", Locator: "#pick-" + strings.ToLower(f.typedTo) + "-fresh", Context: f.typedTo + " Row", Actions: []string{"click"}},
				driver.Element{Role: "button", Label: "Select", Locator: "#pick-other", Context: "Other Row", Actions: []string{"click"}},
			)
		}
		s = driver.Screen{App: f.name, URL: f.url, Title: "Filter List", Elements: els}
	case "filter_done":
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Filter Done",
			Elements: []driver.Element{
				{Role: "button", Label: "Done", Locator: "#done-ok", Actions: []string{"click"}},
			},
		}
	case "filter_confirmed":
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Filter Confirmed",
			Elements: []driver.Element{
				{Role: "button", Label: "Reset", Locator: "#filter-reset", Actions: []string{"click"}},
			},
		}
	case "modal_page":
		els := []driver.Element{
			{Role: "button", Label: "Home", Locator: "#nav-1", Actions: []string{"click"}},
			{Role: "button", Label: "Profile", Locator: "#nav-2", Actions: []string{"click"}},
			{Role: "button", Label: "Billing", Locator: "#nav-3", Actions: []string{"click"}},
			{Role: "button", Label: "Team", Locator: "#nav-4", Actions: []string{"click"}},
			{Role: "button", Label: "Open Dialog", Locator: "#open-modal", Actions: []string{"click"}},
			{Role: "button", Label: "Finish", Locator: "#after-modal", Actions: []string{"click"}},
		}
		if f.modalOpen {
			els = append(els, driver.Element{Role: "button", Label: "Confirm Action", Locator: "#confirm-modal", Actions: []string{"click"}})
		}
		if f.modalConfirmed {
			els = append(els, driver.Element{Role: "button", Label: "Confirmed", Locator: "#confirmed-badge", Actions: []string{"click"}})
		}
		s = driver.Screen{App: f.name, Title: "Modal Page", Elements: els}
	case "modal_done":
		s = driver.Screen{
			App:   f.name,
			Title: "Modal Done",
			Elements: []driver.Element{
				{Role: "button", Label: "Reset", Locator: "#modal-reset", Actions: []string{"click"}},
			},
		}
	case "admin_dash":
		txt := []string{"Dashboard"}
		if f.ajaxTick > 0 {
			txt = append(txt, "notification_area updated "+strings.Repeat("!", f.ajaxTick))
		}
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Admin Dashboard",
			Elements: []driver.Element{
				{Role: "button", Label: "Reports", Locator: "#reports", Actions: []string{"click"}},
				{Role: "button", Label: "Sales", Locator: "#sales", Actions: []string{"click"}},
				{Role: "button", Label: "Catalog", Locator: "#catalog", Actions: []string{"click"}},
				{Role: "button", Label: "Customers", Locator: "#customers", Actions: []string{"click"}},
			},
			Text: txt,
		}
	case "admin_reports":
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Admin Reports",
			Elements: []driver.Element{
				{Role: "link", Label: "Orders", Locator: "#sales-orders", Actions: []string{"click"}},
				{Role: "button", Label: "Sales", Locator: "#sales", Actions: []string{"click"}},
			},
		}
	case "admin_orders":
		s = driver.Screen{
			App:   f.name,
			URL:   f.url,
			Title: "Admin Orders",
			Elements: []driver.Element{
				{Role: "button", Label: "Export", Locator: "#export-orders", Actions: []string{"click"}},
			},
		}
	}
	if wantImage {
		s.ImagePNG = renderPNG(240, 245, 250)
	}
	return s, nil
}

func (f *fakeApp) Act(_ context.Context, a driver.Action) error {
	if f.onAct != nil {
		f.onAct(a)
	}
	f.clickedLoc = a.Locator
	if a.Kind == "open" {
		f.url = a.Input
		f.typedTo = ""
		if strings.Contains(a.Input, "lyft") {
			f.page = "lyft_rides"
		} else if strings.Contains(a.Input, "grocery.app/search") {
			f.page = "grocery_search"
		} else if strings.Contains(a.Input, "market.app/search") {
			f.page = "market_search"
		} else if strings.Contains(a.Input, "grocery.app") || strings.Contains(a.Input, "market.app") {
			f.page = "grocery_home"
		} else {
			f.page = "inbox"
		}
		return nil
	}
	if a.Kind == "hotkey" && a.Input == "Enter" && f.page == "grocery_home" {
		if f.name == "market.app" {
			f.url = "https://market.app/search?q=" + url.QueryEscape(f.typedTo)
			f.page = "market_search"
			return nil
		}
		f.url = "https://grocery.app/search?q=" + url.QueryEscape(f.typedTo) + "&tab=all&sid=a1b2c3d4e5f6a7b8"
		f.page = "grocery_search"
		return nil
	}
	switch a.Locator {
	case "#accept":
		f.popup = false
	case "#compose", "#new-mail-btn":
		f.page = "compose"
	case "#settings-back":
		f.page = "inbox"
	case "#to":
		f.typedTo = a.Input
	case "#q":
		f.typedTo = a.Input
	case "#go":
		f.url = "https://grocery.app/search?q=" + url.QueryEscape(f.typedTo) + "&tab=all&sid=a1b2c3d4e5f6a7b8"
		f.page = "grocery_search"
	case "#add-milk", "#add-milk-sp", "#add-choc", "#add-2pct", "#add-eggs", "#add-choc-ban", "#add-banana", "#add-eggs-row", "#add-chips-row", "#add-banana-row", "#add-upsell":
		f.page = "grocery_added"
	case "#send", "#send-v2", "#dispatch-v3":
		if f.typedTo != "" && !f.stayCompose {
			f.page = "sent"
		}
	case "#back":
		f.page = "inbox"
	case "ocr:oct 14 ride@0_1", "ocr:oct 18 ride@0_1", "ocr:oct 22 ride@0_1":
		f.page = "lyft_detail"
	case "ocr:view receipt@1_2":
		f.page = "lyft_receipt"
	case "#sp-1", "#org-1", "#sp-2", "#org-2":
		f.page = "shop_product"
	case "#copy-item", "#copy-item-2":
	case "#item-input":
		f.typedTo = a.Input
	case "#save-item":
		if f.typedTo != "" {
			f.savedItems = append(f.savedItems, f.typedTo)
			f.page = "appb_saved"
		}
	case "#filter-q":
		f.typedTo = a.Input
	case "#done-ok":
		f.page = "filter_confirmed"
	case "#open-modal":
		if f.dropFirstOpen {
			f.dropFirstOpen = false
		} else {
			f.modalOpen = true
		}
	case "#confirm-modal":
		f.modalOpen = false
		f.modalConfirmed = true
	case "#after-modal":
		f.page = "modal_done"
	case "#reports":
		if f.dropClicks > 0 {
			f.dropClicks--
			f.ajaxTick++
		} else {
			f.page = "admin_reports"
		}
	case "#sales-orders":
		f.page = "admin_orders"
	default:
		if strings.HasPrefix(a.Locator, "#pick-") {
			f.clickedPick = a.Locator
			f.page = "filter_done"
		}
	}
	return nil
}

func (f *fakeApp) Eval(_ context.Context, js string) (string, error) {
	if js == "" {
		raw, _ := json.Marshal(map[string]any{
			"url":   f.url,
			"title": f.page,
			"text":  "Secret extract payload alice@secret.com",
		})
		return string(raw), nil
	}
	return `{"page":"` + f.page + `","js":"` + js + `"}`, nil
}

func (f *fakeApp) Close() error {
	f.closed.Store(true)
	return nil
}

func callToolJSON[T any](t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (T, bool) {
	t.Helper()
	var out T
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s call failed: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("%s returned tool error: %+v", name, res.Content)
	}
	hasImg := false
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
				t.Fatalf("decode %s: %v (%s)", name, err, tc.Text)
			}
		}
		if ic, ok := c.(*mcp.ImageContent); ok && len(ic.Data) > 0 {
			hasImg = true
		}
	}
	return out, hasImg
}

func callJSON(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (engine.Result, bool) {
	t.Helper()
	return callToolJSON[engine.Result](t, cs, name, args)
}

func TestStateGraphMCPComponent(t *testing.T) {
	var deciderCalls atomic.Int32
	mockGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deciderCalls.Add(1)
		var req struct {
			Input     any `json:"input"`
			Questions map[string]struct {
				Type     string            `json:"type"`
				Criteria map[string]string `json:"criteria"`
			} `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		inRaw, _ := json.Marshal(req.Input)
		inStr := string(inRaw)
		answers := map[string]any{}
		for k, q := range req.Questions {
			if q.Type == "noul" {
				noul := 0.05
				if strings.Contains(inStr, "Delete Account") {
					noul = 0.92
				}
				answers[k] = map[string]any{"type": "noul", "noul": noul, "confidence": 0.95}
				continue
			}
			chosen := "other"
			probs := map[string]float64{"other": 0.9}
			for id, desc := range q.Criteria {
				if strings.Contains(inStr, "send_email") && strings.Contains(desc, "Write Mail") {
					chosen = id
					probs = map[string]float64{id: 0.82, "other": 0.1}
					break
				}
				if strings.Contains(inStr, "send_email") && strings.Contains(desc, "Delete Account") {
					chosen = id
					probs = map[string]float64{id: 0.88, "other": 0.08}
					break
				}
			}
			answers[k] = map[string]any{"type": "choice", "choice": chosen, "confidence": probs[chosen], "probabilities": probs}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": answers})
	}))
	defer mockGoogle.Close()
	t.Setenv("GOOGLE_GEMINI_BASE_URL", mockGoogle.URL)

	tmpDir := t.TempDir()
	eventsPath := filepath.Join(tmpDir, "events.jsonl")
	t.Setenv("STATEGRAPH_EVENTS", eventsPath)

	dbPath := filepath.Join(tmpDir, "graph.db")
	store, err := graph.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	dec, err := external.New(t.Context(), "google", "gemini-decision-1", "test-key")
	if err != nil {
		t.Fatal(err)
	}

	var current *fakeApp
	var appA, appB *fakeApp
	var batchDrv *batchFakeApp
	var lastFilter atomic.Pointer[fakeApp]
	var lastGrocery atomic.Pointer[fakeApp]
	var lastAdmin atomic.Pointer[fakeApp]
	var adminDrop atomic.Int32
	var grocerySkeleton, commitInFlight, commitMax atomic.Int32
	var canaryMode, parallelBreak, groceryCommitCheck atomic.Bool
	var opened atomic.Int32
	var fastSettleCalls, fastObserveCalls, fastEvalErrCalls atomic.Int32
	var fastSawBudget atomic.Bool
	var capApps []*fakeApp
	var marketMu sync.Mutex
	var marketClicked []string
	eng := engine.New(store, dec, func(_ context.Context, target driver.Target) (driver.Driver, error) {
		switch target.App {
		case "app-a":
			return appA, nil
		case "app-b":
			return appB, nil
		case "batch.app":
			return batchDrv, nil
		}
		if target.URL != "" {
			opened.Add(1)
			if strings.Contains(target.URL, "fast.app") {
				return &settlerFakeApp{
					url:            target.URL,
					settleCalls:    &fastSettleCalls,
					observeCalls:   &fastObserveCalls,
					evalOnErrCalls: &fastEvalErrCalls,
					sawBatchBudget: &fastSawBudget,
				}, nil
			}
			if strings.Contains(target.URL, "filter.app") {
				fa := &fakeApp{name: "filter.app", page: "filter_list", url: target.URL}
				lastFilter.Store(fa)
				return fa, nil
			}
			if strings.Contains(target.URL, "lyft") {
				return &fakeApp{name: "lyft.app", page: "lyft_rides", url: target.URL}, nil
			}
			if strings.Contains(target.URL, "grocery.app") {
				page := "grocery_home"
				if strings.Contains(target.URL, "/search") {
					page = "grocery_search"
				}
				fa := &fakeApp{name: "grocery.app", page: page, url: target.URL}
				fa.skeletonLeft.Store(grocerySkeleton.Load())
				if groceryCommitCheck.Load() {
					fa.onAct = func(a driver.Action) {
						if a.Kind == "click" {
							cur := commitInFlight.Add(1)
							for m := commitMax.Load(); cur > m && !commitMax.CompareAndSwap(m, cur); m = commitMax.Load() {
							}
							time.Sleep(25 * time.Millisecond)
							commitInFlight.Add(-1)
						}
					}
				}
				lastGrocery.Store(fa)
				return fa, nil
			}
			if strings.Contains(target.URL, "market.app") {
				page := "grocery_home"
				if strings.Contains(target.URL, "/search") {
					page = "market_search"
				}
				fa := &fakeApp{name: "market.app", page: page, url: target.URL}
				fa.onAct = func(a driver.Action) {
					if a.Kind == "click" {
						marketMu.Lock()
						marketClicked = append(marketClicked, a.Locator)
						marketMu.Unlock()
					}
				}
				return fa, nil
			}
			if strings.Contains(target.URL, "cap.app") {
				fa := &fakeApp{name: "cap.app", page: "inbox", url: target.URL}
				capApps = append(capApps, fa)
				return fa, nil
			}
			if strings.Contains(target.URL, "admin.app") {
				fa := &fakeApp{name: "admin.app", page: "admin_dash", url: target.URL, dropClicks: int(adminDrop.Load())}
				lastAdmin.Store(fa)
				return fa, nil
			}
			fa := &fakeApp{name: "mail.app", page: "inbox", url: target.URL, canaryBreak: parallelBreak.Load()}
			if canaryMode.Load() {
				var acts int
				fa.onAct = func(driver.Action) {
					acts++
					if acts == 4 {
						fa.canaryBreak = true
					}
				}
			}
			return fa, nil
		}
		return current, nil
	})
	eng.SetSettle(time.Millisecond)
	defer eng.CloseAll()

	server := New(eng, store)
	st, ct := mcp.NewInMemoryTransports()
	if _, err := server.Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "1.0.0"}, nil)
	cs, err := client.Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	current = &fakeApp{name: "mail.app", page: "inbox"}
	r1, hasImg := callJSON(t, cs, "run", map[string]any{
		"app":    "mail.app",
		"goal":   "send_email",
		"params": map[string]string{"recipient": "alice@secret.com"},
	})
	if r1.Status != "need_decision" || !hasImg || r1.SessionID == "" {
		t.Fatalf("cold run expected need_decision with PNG: %+v img=%v", r1, hasImg)
	}
	r1, _ = callJSON(t, cs, "act", map[string]any{"session_id": r1.SessionID, "action": "click", "index": 0})
	r1, _ = callJSON(t, cs, "act", map[string]any{"session_id": r1.SessionID, "action": "type", "index": 0, "input": "alice@secret.com", "param_slot": "recipient"})
	r1, _ = callJSON(t, cs, "act", map[string]any{"session_id": r1.SessionID, "action": "click", "index": 1})
	if len(r1.RecordedSteps) != 0 {
		t.Fatalf("expected act to omit recorded_steps: %+v", r1.RecordedSteps)
	}
	done1, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": r1.SessionID})
	if done1.Status != "done" || current.page != "sent" || len(done1.Recipe) != 3 {
		t.Fatalf("cold teach failed: %+v page=%s", done1, current.page)
	}

	decBefore := deciderCalls.Load()
	current = &fakeApp{name: "mail.app", page: "inbox", driftedSend: true}
	r2, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "mail.app",
		"goal":   "send_email",
		"params": map[string]string{"recipient": "bob@private.io"},
	})
	if r2.Status != "done" || r2.GraphSteps != 3 || r2.DecisionSteps != 0 || deciderCalls.Load() != decBefore || current.typedTo != "bob@private.io" {
		t.Fatalf("warm Layer 1 replay + Role+Label fallback failed: %+v decCalls=%d typed=%q", r2, deciderCalls.Load()-decBefore, current.typedTo)
	}
	extDone, _ := callToolJSON[engine.ExtractResult](t, cs, "extract", map[string]any{"session_id": r2.SessionID})
	if extDone.SessionID != r2.SessionID || extDone.Data == nil {
		t.Fatalf("session should stay open after done for follow-up extract: %+v", extDone)
	}

	decBefore = deciderCalls.Load()
	current = &fakeApp{name: "mail.app", page: "compose"}
	jmp, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "mail.app",
		"goal":   "send_email",
		"params": map[string]string{"recipient": "jump@x.io"},
	})
	if jmp.Status != "done" || deciderCalls.Load() != decBefore || !slices.Contains(jmp.Trace, "L1:jump->1") || current.page != "sent" || current.typedTo != "jump@x.io" {
		t.Fatalf("mid-flow jump failed: %+v decCalls=%d page=%s", jmp, deciderCalls.Load()-decBefore, current.page)
	}

	current = &fakeApp{name: "mail.app", page: "settings"}
	nav, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "go_inbox"})
	nav, _ = callJSON(t, cs, "act", map[string]any{"session_id": nav.SessionID, "action": "click", "index": 0})
	navDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": nav.SessionID})
	if navDone.Status != "done" || current.page != "inbox" {
		t.Fatalf("teach settings->inbox edge failed: %+v", navDone)
	}
	decBefore = deciderCalls.Load()
	current = &fakeApp{name: "mail.app", page: "settings"}
	unparam, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "mail.app",
		"goal":   "go_inbox",
		"params": map[string]string{"query": "missing"},
	})
	if unparam.Status != "need_decision" || deciderCalls.Load() != decBefore || !strings.Contains(unparam.Reason, "no parameter bindings") {
		t.Fatalf("param-coverage guard failed: %+v decCalls=%d", unparam, deciderCalls.Load()-decBefore)
	}
	_, _ = callJSON(t, cs, "mark_goal", map[string]any{"session_id": unparam.SessionID, "ok": false})

	current = &fakeApp{name: "mail.app", page: "compose"}
	numCold, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "set_offset"})
	numCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": numCold.SessionID, "action": "type", "index": 0, "input": "-50"})
	numDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": numCold.SessionID})
	if numDone.Status != "done" || len(numDone.Recipe) != 1 || numDone.Recipe[0].Input != "-50" || numDone.Recipe[0].ParamSlot != "" {
		t.Fatalf("safe numeric literal teach failed: %+v", numDone.Recipe)
	}
	current = &fakeApp{name: "mail.app", page: "compose"}
	numWarm, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "set_offset"})
	if numWarm.Status != "done" || numWarm.GraphSteps != 1 || current.typedTo != "-50" {
		t.Fatalf("safe numeric literal replay failed: %+v typed=%q", numWarm, current.typedTo)
	}

	current = &fakeApp{name: "mail.app", page: "inbox"}
	rFallback, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "mail.app",
		"goal":   "send_email",
		"params": map[string]string{"to_addr": "single@slot.io"},
	})
	if rFallback.Status != "done" || rFallback.GraphSteps != 3 || current.typedTo != "single@slot.io" {
		t.Fatalf("single-slot param fallback failed: %+v typed=%q", rFallback, current.typedTo)
	}

	decBefore = deciderCalls.Load()
	current = &fakeApp{name: "mail.app", page: "unrelated"}
	drifted, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "mail.app",
		"goal":   "send_email",
		"params": map[string]string{"recipient": "drift@x.io"},
	})
	if drifted.Status != "need_decision" || deciderCalls.Load() != decBefore {
		t.Fatalf("drift guard should refuse L2 with 0 calls: %+v decCalls=%d", drifted, deciderCalls.Load()-decBefore)
	}
	_, _ = callJSON(t, cs, "mark_goal", map[string]any{"session_id": drifted.SessionID, "ok": false})

	decBefore = deciderCalls.Load()
	current = &fakeApp{name: "mail.app", page: "inbox", dangerDrift: true}
	blocked, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "mail.app",
		"goal":   "send_email",
		"params": map[string]string{"recipient": "safe@x.io"},
	})
	if blocked.Status != "need_decision" || deciderCalls.Load() != decBefore+2 || current.page != "inbox" {
		t.Fatalf("irreversibility safety gate failed: %+v decCalls=%d page=%s", blocked, deciderCalls.Load()-decBefore, current.page)
	}
	_, _ = callJSON(t, cs, "mark_goal", map[string]any{"session_id": blocked.SessionID, "ok": false})

	current = &fakeApp{name: "mail.app", page: "inbox", driftedLabel: true}
	r3, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "mail.app",
		"goal":   "send_email",
		"params": map[string]string{"recipient": "carol@work.org"},
	})
	if r3.Status != "done" || r3.DecisionSteps != 1 || r3.GraphSteps != 2 || current.typedTo != "carol@work.org" {
		t.Fatalf("Layer 2 per-step regrounding failed: %+v typed=%q", r3, current.typedTo)
	}

	current = &fakeApp{name: "mail.app", page: "inbox", popup: true}
	pop, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "send_email", "params": map[string]string{"recipient": "dan@x.io"}})
	pop, _ = callJSON(t, cs, "act", map[string]any{"session_id": pop.SessionID, "action": "click", "index": 0})
	if pop.Status != "done" || current.typedTo != "dan@x.io" {
		t.Fatalf("overlay dismiss + resume failed: %+v typed=%q", pop, current.typedTo)
	}
	decBefore = deciderCalls.Load()
	current = &fakeApp{name: "mail.app", page: "inbox", popup: true}
	pop2, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "send_email", "params": map[string]string{"recipient": "eva@x.io"}})
	if pop2.Status != "done" || pop2.GraphSteps != 4 || pop2.DecisionSteps != 0 || deciderCalls.Load() != decBefore || current.typedTo != "eva@x.io" {
		t.Fatalf("deterministic Layer 1 overlay dismiss failed: %+v decCalls=%d", pop2, deciderCalls.Load()-decBefore)
	}

	shotDir := filepath.Join(tmpDir, "lyft-shots")
	lyftParams := []map[string]string{
		{"ride": "Oct 14 Ride"},
		{"ride": "Oct 18 Ride"},
		{"ride": "Oct 22 Ride"},
	}
	lyftCold, _ := callJSON(t, cs, "run", map[string]any{
		"app":             "lyft.app",
		"url":             "https://ride.lyft.com/history",
		"goal":            "save_receipt",
		"params_list":     lyftParams,
		"save_screenshot": filepath.Join(shotDir, "lyft_{ride}.png"),
	})
	if lyftCold.Status != "need_decision" {
		t.Fatalf("lyft cold OCR pause failed: %+v", lyftCold)
	}
	decBefore = deciderCalls.Load()
	lyftCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": lyftCold.SessionID, "action": "click", "index": 0, "param_slot": "ride"})
	lyftCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": lyftCold.SessionID, "action": "click", "index": 0})
	lyftDone, lyftImg := callJSON(t, cs, "mark_goal", map[string]any{"session_id": lyftCold.SessionID})
	if lyftDone.Status != "done" || lyftImg || lyftDone.DecisionCalls != 0 || deciderCalls.Load() != decBefore || lyftDone.Batch == nil || lyftDone.Batch.Done != 2 || lyftDone.Batch.Failed != 0 {
		t.Fatalf("lyft OCR batch replay failed: %+v img=%v decCalls=%d batch=%+v", lyftDone, lyftImg, deciderCalls.Load()-decBefore, lyftDone.Batch)
	}
	for _, name := range []string{"lyft_Oct_14_Ride.png", "lyft_Oct_18_Ride.png", "lyft_Oct_22_Ride.png"} {
		info, err := os.Stat(filepath.Join(shotDir, name))
		if err != nil || info.Size() == 0 {
			t.Fatalf("expected non-zero lyft screenshot %s: err=%v info=%v", name, err, info)
		}
	}
	shotDir2 := filepath.Join(tmpDir, "lyft-warm")
	decBefore = deciderCalls.Load()
	lyftWarm, lyftWarmImg := callToolJSON[engine.BatchRunResult](t, cs, "run", map[string]any{
		"app":             "lyft.app",
		"url":             "https://ride.lyft.com/history",
		"goal":            "save_receipt",
		"params_list":     lyftParams,
		"save_screenshot": filepath.Join(shotDir2, "lyft_{ride}.png"),
	})
	if lyftWarmImg || lyftWarm.Done != 3 || lyftWarm.Failed != 0 || deciderCalls.Load() != decBefore {
		t.Fatalf("lyft warm batch failed: %+v img=%v decCalls=%d", lyftWarm, lyftWarmImg, deciderCalls.Load()-decBefore)
	}
	for _, name := range []string{"lyft_Oct_14_Ride.png", "lyft_Oct_18_Ride.png", "lyft_Oct_22_Ride.png"} {
		info, err := os.Stat(filepath.Join(shotDir2, name))
		if err != nil || info.Size() == 0 {
			t.Fatalf("expected non-zero warm lyft screenshot %s: err=%v info=%v", name, err, info)
		}
	}

	current = &fakeApp{name: "shop.app", page: "shop_results"}
	shop, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "shop.app",
		"goal":   "open_product",
		"params": map[string]string{"product": "Sony XM5 Headphones"},
	})
	shop, _ = callJSON(t, cs, "act", map[string]any{"session_id": shop.SessionID, "action": "click", "index": 1, "param_slot": "product"})
	shopDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": shop.SessionID})
	if shopDone.Status != "done" || len(shopDone.Recipe) != 1 || shopDone.Recipe[0].MatchBy != "param_item" {
		t.Fatalf("shop param_item teach failed: %+v", shopDone.Recipe)
	}
	decBefore = deciderCalls.Load()
	current = &fakeApp{name: "shop.app", page: "shop_results"}
	shopReplay, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "shop.app",
		"goal":   "open_product",
		"params": map[string]string{"product": "AirPods"},
	})
	if shopReplay.Status != "done" || shopReplay.DecisionSteps != 0 || deciderCalls.Load() != decBefore || current.clickedLoc != "#org-2" {
		t.Fatalf("organic param_item tie-breaker failed: %+v decCalls=%d clicked=%q", shopReplay, deciderCalls.Load()-decBefore, current.clickedLoc)
	}

	coldBatch, _ := callJSON(t, cs, "run", map[string]any{
		"app":         "mail.app",
		"goal":        "cold_send_batch",
		"url":         "https://mail.app/inbox",
		"params_list": []map[string]string{{"recipient": "b1@x.io"}, {"recipient": "b2@x.io"}, {"recipient": "b3@x.io"}},
	})
	if coldBatch.Status != "need_decision" || coldBatch.SessionID == "" {
		t.Fatalf("cold batch expected need_decision pause on item 1: %+v", coldBatch)
	}
	coldBatch, _ = callJSON(t, cs, "act", map[string]any{"session_id": coldBatch.SessionID, "action": "click", "index": 0})
	coldBatch, _ = callJSON(t, cs, "act", map[string]any{"session_id": coldBatch.SessionID, "action": "type", "index": 0, "input": "b1@x.io", "param_slot": "recipient"})
	coldBatch, _ = callJSON(t, cs, "act", map[string]any{"session_id": coldBatch.SessionID, "action": "click", "index": 1})
	coldDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": coldBatch.SessionID})
	if coldDone.Status != "done" || coldDone.Batch == nil || coldDone.Batch.Done != 2 || coldDone.Batch.Failed != 0 {
		t.Fatalf("cold batch mark_goal auto-replay failed: %+v batch=%+v", coldDone, coldDone.Batch)
	}

	parallelBreak.Store(true)
	parBatch, _ := callToolJSON[engine.BatchRunResult](t, cs, "run", map[string]any{
		"app":         "mail.app",
		"goal":        "cold_send_batch",
		"url":         "https://mail.app/inbox",
		"concurrency": 3,
		"params_list": []map[string]string{{"recipient": "p1@x.io"}, {"recipient": "p2@x.io"}, {"recipient": "p3@x.io"}},
	})
	if parBatch.Failed != 1 || parBatch.Paused != 2 || parBatch.Review == nil || parBatch.Review.SessionID == "" {
		t.Fatalf("parallel batch expected 1 review + 2 paused: %+v", parBatch)
	}
	parallelBreak.Store(false)
	parResumed, _ := callJSON(t, cs, "act", map[string]any{"session_id": parBatch.Review.SessionID, "action": "click", "index": 1})
	if parResumed.Status != "done" || parResumed.Batch == nil || parResumed.Batch.Done != 2 || parResumed.Batch.Failed != 0 || len(parResumed.Recipe) != 3 {
		t.Fatalf("parallel batch review + auto-resume failed: %+v batch=%+v recipe=%+v", parResumed, parResumed.Batch, parResumed.Recipe)
	}

	canaryMode.Store(true)
	cb, _ := callJSON(t, cs, "run", map[string]any{
		"app":         "mail.app",
		"goal":        "canary_batch",
		"url":         "https://mail.app/inbox",
		"browser":     "safari",
		"params_list": []map[string]string{{"recipient": "c1@x.io"}, {"recipient": "c2@x.io"}, {"recipient": "c3@x.io"}},
	})
	cb, _ = callJSON(t, cs, "act", map[string]any{"session_id": cb.SessionID, "action": "click", "index": 0})
	cb, _ = callJSON(t, cs, "act", map[string]any{"session_id": cb.SessionID, "action": "type", "index": 0, "input": "c1@x.io", "param_slot": "recipient"})
	cb, _ = callJSON(t, cs, "act", map[string]any{"session_id": cb.SessionID, "action": "click", "index": 1})
	cbRes, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": cb.SessionID})
	canaryMode.Store(false)
	if cbRes.Batch == nil || cbRes.Batch.Failed != 1 || cbRes.Batch.Paused != 1 || cbRes.Batch.Review == nil || cbRes.Batch.Review.SessionID == "" {
		t.Fatalf("expected canary pause with live review session: %+v", cbRes.Batch)
	}
	revID := cbRes.Batch.Review.SessionID
	_, _ = callJSON(t, cs, "act", map[string]any{"session_id": revID, "action": "click", "index": 1, "resume": false})
	resumed, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": revID})
	if resumed.Status != "done" || resumed.Batch == nil || resumed.Batch.Done != 1 || resumed.Batch.Failed != 0 || len(resumed.Recipe) != 3 || resumed.Recipe[2].Locator != "#dispatch-v3" {
		t.Fatalf("canary repair + auto-resume failed: %+v batch=%+v recipe=%+v", resumed, resumed.Batch, resumed.Recipe)
	}

	appA = &fakeApp{name: "app-a", page: "appa"}
	appB = &fakeApp{name: "app-b", page: "appb"}
	ma, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "app-a",
		"goal":   "transfer_item",
		"params": map[string]string{"item": "Widget Alpha"},
	})
	ma, _ = callJSON(t, cs, "act", map[string]any{"session_id": ma.SessionID, "action": "click", "index": 0, "param_slot": "item"})
	ma, _ = callJSON(t, cs, "act", map[string]any{"session_id": ma.SessionID, "app": "app-b"})
	ma, _ = callJSON(t, cs, "act", map[string]any{"session_id": ma.SessionID, "action": "type", "index": 0, "input": "Widget Alpha", "param_slot": "item"})
	ma, _ = callJSON(t, cs, "act", map[string]any{"session_id": ma.SessionID, "action": "click", "index": 1})
	maDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": ma.SessionID})
	if maDone.Status != "done" || len(maDone.Recipe) != 3 || maDone.Recipe[0].MatchBy != "param_row" || maDone.Recipe[1].App != "app-b" {
		t.Fatalf("multi-app recipe teach failed: %+v", maDone.Recipe)
	}
	decBefore = deciderCalls.Load()
	appA = &fakeApp{name: "app-a", page: "appa"}
	appB = &fakeApp{name: "app-b", page: "appb"}
	maReplay, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "app-a",
		"goal":   "transfer_item",
		"params": map[string]string{"item": "Gadget Beta"},
	})
	if maReplay.Status != "done" || maReplay.GraphSteps != 3 || deciderCalls.Load() != decBefore || len(appB.savedItems) != 1 || appB.savedItems[0] != "Gadget Beta" {
		t.Fatalf("multi-app Layer 1 replay failed: %+v saved=%v", maReplay, appB.savedItems)
	}

	gCold, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "grocery.app",
		"url":    "https://grocery.app/",
		"goal":   "add_grocery",
		"params": map[string]string{"item": "Organic Whole Milk"},
	})
	gCold, _ = callJSON(t, cs, "act", map[string]any{
		"session_id": gCold.SessionID,
		"action":     "open",
		"url":        "https://grocery.app/search?q=Organic+Whole+Milk&tab=all&sid=a1b2c3d4e5f6a7b8",
	})
	gCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": gCold.SessionID, "action": "click", "index": 1, "param_slot": "match"})
	gDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": gCold.SessionID})
	if gDone.Status != "done" || len(gDone.Recipe) != 2 || gDone.Recipe[0].MatchBy != "url_template" || gDone.Recipe[0].URL != "https://grocery.app/search?q={item}&tab=all" || gDone.Recipe[1].MatchBy != "param_item" {
		t.Fatalf("url_template + param_item teach failed: %+v", gDone.Recipe)
	}
	decBefore = deciderCalls.Load()
	gReplay, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "grocery.app",
		"url":    "https://grocery.app/",
		"goal":   "add_grocery",
		"params": map[string]string{"item": "2% Reduced Fat Milk"},
	})
	if gReplay.Status != "done" || gReplay.GraphSteps != 2 || gReplay.DecisionSteps != 0 || deciderCalls.Load() != decBefore || lastGrocery.Load().url != "https://grocery.app/search?q=2%25+Reduced+Fat+Milk&tab=all" || lastGrocery.Load().clickedLoc != "#add-2pct" {
		t.Fatalf("url_template + param_item replay failed: %+v url=%q clicked=%q decCalls=%d", gReplay, lastGrocery.Load().url, lastGrocery.Load().clickedLoc, deciderCalls.Load()-decBefore)
	}
	decBefore = deciderCalls.Load()
	gOrg, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "grocery.app",
		"url":    "https://grocery.app/",
		"goal":   "add_grocery",
		"params": map[string]string{"item": "Organic Whole Milk"},
	})
	if gOrg.Status != "done" || gOrg.DecisionSteps != 0 || deciderCalls.Load() != decBefore || lastGrocery.Load().clickedLoc != "#add-milk" {
		t.Fatalf("organic precision ranking failed: %+v clicked=%q decCalls=%d", gOrg, lastGrocery.Load().clickedLoc, deciderCalls.Load()-decBefore)
	}
	decBefore = deciderCalls.Load()
	gBan, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "grocery.app",
		"url":    "https://grocery.app/",
		"goal":   "add_grocery",
		"params": map[string]string{"item": "bananas"},
	})
	if gBan.Status != "done" || gBan.DecisionSteps != 0 || deciderCalls.Load() != decBefore || lastGrocery.Load().clickedLoc != "#add-banana" {
		t.Fatalf("plural precision ranking failed: %+v clicked=%q decCalls=%d", gBan, lastGrocery.Load().clickedLoc, deciderCalls.Load()-decBefore)
	}
	decBefore = deciderCalls.Load()
	groceryCommitCheck.Store(true)
	gBatch, _ := callToolJSON[engine.BatchRunResult](t, cs, "run", map[string]any{
		"app":         "grocery.app",
		"url":         "https://grocery.app/",
		"goal":        "add_grocery",
		"concurrency": 3,
		"params_list": []map[string]string{
			{"item": "Organic Whole Milk"},
			{"item": "Unicorn Dragonfruit"},
			{"item": "Free Range Eggs"},
			{"item": "2% Reduced Fat Milk"},
			{"item": "bananas"},
		},
	})
	groceryCommitCheck.Store(false)
	if gBatch.Done != 4 || gBatch.Failed != 1 || gBatch.Paused != 0 || gBatch.Review != nil || gBatch.Items[1].Status != "need_decision" || !strings.Contains(gBatch.Items[1].Reason, "top visible:") || commitMax.Load() != 1 {
		t.Fatalf("non-halting param_item miss / serialized commit batch failed: %+v maxInFlight=%d", gBatch, commitMax.Load())
	}

	decBefore = deciderCalls.Load()
	grocerySkeleton.Store(2)
	eng.SetSettle(10 * time.Millisecond)
	tSkel := time.Now()
	gSkel, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "grocery.app",
		"url":    "https://grocery.app/",
		"goal":   "add_grocery",
		"params": map[string]string{"item": "Organic Whole Milk"},
	})
	skelDur := time.Since(tSkel)
	eng.SetSettle(time.Millisecond)
	grocerySkeleton.Store(0)
	if gSkel.Status != "done" || gSkel.DecisionSteps != 0 || deciderCalls.Load() != decBefore || lastGrocery.Load().clickedLoc != "#add-milk" || skelDur > 1500*time.Millisecond {
		t.Fatalf("loading skeleton hydration / fast waitBusy failed: %+v clicked=%q decCalls=%d dur=%v", gSkel, lastGrocery.Load().clickedLoc, deciderCalls.Load()-decBefore, skelDur)
	}

	mCold, _ := callJSON(t, cs, "run", map[string]any{
		"app":  "market.app",
		"url":  "https://market.app/",
		"goal": "Add item to Fresh Eggs Market basket",
		"params_list": []map[string]string{
			{"query": "Large Eggs"},
			{"query": "Unicorn Fruit"},
			{"query": "bananas"},
		},
	})
	if mCold.Status != "need_decision" || mCold.SessionID == "" {
		t.Fatalf("param_row cold batch pause failed: %+v", mCold)
	}
	mCold, _ = callJSON(t, cs, "act", map[string]any{
		"session_id": mCold.SessionID,
		"steps": []map[string]any{
			{"action": "type", "index": 0, "input": "Large Eggs", "param_slot": "query"},
			{"action": "hotkey", "input": "Enter"},
		},
	})
	mCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": mCold.SessionID, "action": "click", "index": 0, "param_slot": "match"})
	mDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": mCold.SessionID})
	if mDone.Status != "done" || len(mDone.Recipe) != 3 || mDone.Recipe[2].MatchBy != "param_row" || mDone.Batch == nil || mDone.Batch.Done != 1 || mDone.Batch.Failed != 1 || mDone.Batch.Paused != 0 || mDone.Batch.Review != nil || mDone.Batch.Items[0].Status != "need_decision" || !strings.Contains(mDone.Batch.Items[0].Reason, "Artisan Sourdough Bread") || mDone.Batch.Items[1].Status != "done" || !slices.Contains(marketClicked, "#add-banana-row") || slices.Contains(marketClicked, "#add-chips-row") || slices.Contains(marketClicked, "#add-upsell") {
		t.Fatalf("param_row batch failed: %+v batch=%+v clicked=%v", mDone, mDone.Batch, marketClicked)
	}

	eng.CloseAll()
	var capIDs []string
	for i := range 18 {
		cr, _ := callJSON(t, cs, "run", map[string]any{
			"app":  "cap.app",
			"url":  "https://cap.app/",
			"goal": "unlearned_cap_goal",
		})
		if cr.Status != "need_decision" || cr.SessionID == "" {
			t.Fatalf("session cap setup failed: %+v", cr)
		}
		capIDs = append(capIDs, cr.SessionID)
		if i == 9 {
			for j := range 10 {
				if capApps[j].closed.Load() {
					t.Fatalf("active session %d prematurely evicted at 10 open", j)
				}
			}
		}
	}
	if len(capApps) != 18 || !capApps[0].closed.Load() || !capApps[1].closed.Load() || capApps[2].closed.Load() || capApps[17].closed.Load() {
		t.Fatalf("hard session cap eviction failed: closed=[%v,%v,%v,...,%v]", capApps[0].closed.Load(), capApps[1].closed.Load(), capApps[2].closed.Load(), capApps[17].closed.Load())
	}
	if _, err := eng.ObserveSession(t.Context(), capIDs[0], false); err == nil {
		t.Fatalf("expected evicted session %s to be gone", capIDs[0])
	}
	if _, err := eng.ObserveSession(t.Context(), capIDs[17], false); err != nil {
		t.Fatalf("expected newest session %s to remain alive: %v", capIDs[17], err)
	}
	eng.CloseAll()

	filterURL := (&url.URL{Scheme: "https", Host: "filter.app", Path: "/list"}).String()
	fCold, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "filter.app",
		"url":    filterURL,
		"goal":   "filter_and_confirm",
		"params": map[string]string{"item": "Alpha"},
	})
	fCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": fCold.SessionID, "action": "type", "index": 0, "input": "Alpha", "param_slot": "item"})
	fCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": fCold.SessionID, "action": "click", "index": 1, "param_slot": "item"})
	fCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": fCold.SessionID, "action": "click", "index": 0})
	fDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": fCold.SessionID})
	if fDone.Status != "done" || len(fDone.Recipe) != 3 || fDone.Recipe[1].MatchBy != "param_row" {
		t.Fatalf("type->param_row teach failed: %+v", fDone.Recipe)
	}
	decBefore = deciderCalls.Load()
	fReplay, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "filter.app",
		"url":    filterURL,
		"goal":   "filter_and_confirm",
		"params": map[string]string{"item": "Gamma"},
	})
	if fReplay.Status != "done" || fReplay.Reason != "recipe completed (no mark_goal needed)" || fReplay.GraphSteps != 3 || fReplay.DecisionSteps != 0 || deciderCalls.Load() != decBefore || lastFilter.Load().clickedPick != "#pick-gamma-fresh" {
		t.Fatalf("type->param_row re-observe failed: %+v pick=%q decCalls=%d", fReplay, lastFilter.Load().clickedPick, deciderCalls.Load()-decBefore)
	}

	fNoParam, _ := callJSON(t, cs, "run", map[string]any{
		"app":  "filter.app",
		"url":  filterURL,
		"goal": "filter_and_confirm",
	})
	if fNoParam.Status != "need_decision" || fNoParam.FailedStep == nil || *fNoParam.FailedStep != 0 {
		t.Fatalf("missing param expected pause at step 0: %+v", fNoParam)
	}
	fUnrelated, _ := callJSON(t, cs, "act", map[string]any{"session_id": fNoParam.SessionID, "action": "hotkey", "input": "Escape"})
	if fUnrelated.Status != "acted" {
		t.Fatalf("unrelated act on missing param should not loop: %+v", fUnrelated)
	}
	_, _ = callJSON(t, cs, "mark_goal", map[string]any{"session_id": fNoParam.SessionID, "ok": false})

	decBefore = deciderCalls.Load()
	fRepair, _ := callJSON(t, cs, "run", map[string]any{
		"app":  "filter.app",
		"url":  filterURL,
		"goal": "filter_and_confirm",
	})
	if fRepair.Status != "need_decision" || fRepair.FailedStep == nil || *fRepair.FailedStep != 0 {
		t.Fatalf("missing param repair setup failed: %+v", fRepair)
	}
	fRepair, _ = callJSON(t, cs, "act", map[string]any{"session_id": fRepair.SessionID, "action": "type", "index": 0, "input": "Delta", "param_slot": "item"})
	if fRepair.Status != "done" || lastFilter.Load().clickedPick != "#pick-delta-fresh" || lastFilter.Load().page != "filter_confirmed" || deciderCalls.Load() != decBefore {
		t.Fatalf("missing-param repair bind + advance failed: %+v pick=%q page=%q decCalls=%d", fRepair, lastFilter.Load().clickedPick, lastFilter.Load().page, deciderCalls.Load()-decBefore)
	}

	current = &fakeApp{name: "modal.app", page: "modal_page"}
	modCold, _ := callJSON(t, cs, "run", map[string]any{"app": "modal.app", "goal": "modal_flow"})
	modCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": modCold.SessionID, "action": "click", "index": 4})
	modCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": modCold.SessionID, "action": "click", "index": 6})
	modCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": modCold.SessionID, "action": "click", "index": 5})
	modDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": modCold.SessionID})
	if modDone.Status != "done" || len(modDone.Recipe) != 3 {
		t.Fatalf("modal flow teach failed: %+v", modDone.Recipe)
	}
	current = &fakeApp{name: "modal.app", page: "modal_page", dropFirstOpen: true}
	modPause, _ := callJSON(t, cs, "run", map[string]any{"app": "modal.app", "goal": "modal_flow"})
	if modPause.Status != "need_decision" || modPause.FailedStep == nil || *modPause.FailedStep != 1 {
		t.Fatalf("modal flow expected pause at step 1: %+v", modPause)
	}
	modRecov, _ := callJSON(t, cs, "act", map[string]any{"session_id": modPause.SessionID, "action": "click", "index": 4})
	if modRecov.Status != "done" || !current.modalConfirmed || current.page != "modal_done" {
		t.Fatalf("prior-step recovery skipped step k: %+v confirmed=%v page=%q", modRecov, current.modalConfirmed, current.page)
	}

	batchDrv = &batchFakeApp{fakeApp: &fakeApp{name: "batch.app", page: "grocery_home"}}
	bCold, bImg := callJSON(t, cs, "run", map[string]any{"app": "batch.app", "goal": "batch_search", "screenshot": true})
	if bCold.Status != "need_decision" || !bImg || batchDrv.obsCalls != 1 {
		t.Fatalf("single-pass Run screenshot failed: status=%q img=%v obsCalls=%d", bCold.Status, bImg, batchDrv.obsCalls)
	}
	bAct, _ := callJSON(t, cs, "act", map[string]any{
		"session_id": bCold.SessionID,
		"steps": []map[string]any{
			{"action": "type", "index": 0, "input": "wrong", "param_slot": "query"},
			{"action": "hotkey", "input": "ctrl+a"},
			{"action": "hotkey", "input": "BackSpace"},
			{"action": "type", "index": 0, "input": "Large Eggs", "param_slot": "query"},
			{"action": "hotkey", "input": "Enter"},
		},
	})
	if bAct.AgentSteps != 5 || len(batchDrv.batchCalls) != 2 || len(batchDrv.batchCalls[0]) != 3 || len(batchDrv.batchCalls[1]) != 2 || len(batchDrv.actCalls) != 0 || batchDrv.typedTo != "Large Eggs" || batchDrv.page != "grocery_search" {
		t.Fatalf("ActBatch coalescing failed: %+v batches=%d/%v acts=%d typed=%q page=%q", bAct, len(batchDrv.batchCalls), batchDrv.batchCalls, len(batchDrv.actCalls), batchDrv.typedTo, batchDrv.page)
	}
	bDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": bCold.SessionID})
	if bDone.Status != "done" || len(bDone.Recipe) != 4 || bDone.Recipe[0].Input != "ctrl+a" || bDone.Recipe[1].Input != "BackSpace" || bDone.Recipe[2].ParamSlot != "query" || bDone.Recipe[3].Input != "Enter" {
		t.Fatalf("compactRecorded clear-hotkey collapse failed: %+v", bDone.Recipe)
	}

	current = &fakeApp{name: "mail.app", page: "compose"}
	calcCold, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "calc_formula"})
	calcCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": calcCold.SessionID, "action": "type", "index": 0, "input": "A1:B12"})
	calcCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": calcCold.SessionID, "action": "hotkey", "input": "Enter"})
	calcCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": calcCold.SessionID, "action": "type", "index": 0, "input": "=SUM(A1:B12)/2"})
	calcDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": calcCold.SessionID})
	if calcDone.Status != "done" || len(calcDone.Recipe) != 3 || calcDone.Recipe[0].Input != "A1:B12" || calcDone.Recipe[0].ParamSlot != "" || calcDone.Recipe[2].Input != "=SUM(A1:B12)/2" || calcDone.Recipe[2].ParamSlot != "" {
		t.Fatalf("calc cell/formula literal teach failed: %+v", calcDone.Recipe)
	}
	decBefore = deciderCalls.Load()
	current = &fakeApp{name: "mail.app", page: "compose"}
	calcWarm, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "calc_formula"})
	if calcWarm.Status != "done" || calcWarm.GraphSteps != 3 || calcWarm.DecisionSteps != 0 || deciderCalls.Load() != decBefore || current.typedTo != "=SUM(A1:B12)/2" {
		t.Fatalf("calc cell/formula literal replay failed: %+v typed=%q", calcWarm, current.typedTo)
	}
	current = &fakeApp{name: "mail.app", page: "compose"}
	piiCold, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "calc_pii"})
	piiCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": piiCold.SessionID, "action": "type", "index": 0, "input": "=123-45-6789"})
	piiCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": piiCold.SessionID, "action": "hotkey", "input": "Enter"})
	piiCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": piiCold.SessionID, "action": "type", "index": 0, "input": "=SUM(A1)+$412.00"})
	piiCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": piiCold.SessionID, "action": "hotkey", "input": "Enter"})
	piiCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": piiCold.SessionID, "action": "type", "index": 0, "input": "alice@secret.com"})
	piiCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": piiCold.SessionID, "action": "hotkey", "input": "Enter"})
	piiCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": piiCold.SessionID, "action": "type", "index": 0, "input": "=D3*24*F3\nalice@secret.com\n"})
	piiDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": piiCold.SessionID})
	if piiDone.Status != "done" || len(piiDone.Recipe) != 7 || piiDone.Recipe[0].Input != "" || piiDone.Recipe[0].ParamSlot == "" || piiDone.Recipe[2].Input != "" || piiDone.Recipe[2].ParamSlot == "" || piiDone.Recipe[4].Input != "" || piiDone.Recipe[4].ParamSlot == "" || piiDone.Recipe[6].Input != "" || piiDone.Recipe[6].ParamSlot == "" {
		t.Fatalf("calc PII rejection failed: %+v", piiDone.Recipe)
	}

	current = &fakeApp{name: "mail.app", page: "compose"}
	calcNlCold, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "calc_enter"})
	calcNlCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": calcNlCold.SessionID, "action": "type", "index": 0, "input": "E3\n"})
	calcNlCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": calcNlCold.SessionID, "action": "hotkey", "input": "Tab"})
	calcNlCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": calcNlCold.SessionID, "action": "type", "index": 0, "input": "=D3*24*F3\n"})
	calcNlCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": calcNlCold.SessionID, "action": "hotkey", "input": "Tab"})
	calcNlCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": calcNlCold.SessionID, "action": "type", "index": 0, "input": "=D3*24*F3\n=D4*24*F4\n"})
	calcNlDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": calcNlCold.SessionID})
	if calcNlDone.Status != "done" || len(calcNlDone.Recipe) != 5 || calcNlDone.Recipe[0].Input != "E3\n" || calcNlDone.Recipe[2].Input != "=D3*24*F3\n" || calcNlDone.Recipe[4].Input != "=D3*24*F3\n=D4*24*F4\n" {
		t.Fatalf("calc trailing newline / multi-cell teach failed: %+v", calcNlDone.Recipe)
	}
	var calcTyped []string
	current = &fakeApp{name: "mail.app", page: "compose", onAct: func(a driver.Action) {
		if a.Kind == "type" {
			calcTyped = append(calcTyped, a.Input)
		}
	}}
	decBefore = deciderCalls.Load()
	calcNlWarm, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "calc_enter"})
	if calcNlWarm.Status != "done" || calcNlWarm.GraphSteps != 5 || calcNlWarm.DecisionSteps != 0 || deciderCalls.Load() != decBefore || !slices.Equal(calcTyped, []string{"E3\n", "=D3*24*F3\n", "=D3*24*F3\n=D4*24*F4\n"}) {
		t.Fatalf("calc trailing newline / multi-cell replay failed: %+v typed=%q", calcNlWarm, calcTyped)
	}

	var seenActs []driver.Action
	current = &fakeApp{name: "mail.app", page: "compose", onAct: func(a driver.Action) {
		seenActs = append(seenActs, a)
	}}
	hkSess, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "hotkey_wait_check"})
	_, _ = callJSON(t, cs, "act", map[string]any{"session_id": hkSess.SessionID, "action": "hotkey", "index": 0, "input": "ctrl+a"})
	_, _ = callJSON(t, cs, "act", map[string]any{"session_id": hkSess.SessionID, "action": "hotkey", "input": "Enter"})
	wAct, _ := callJSON(t, cs, "act", map[string]any{"session_id": hkSess.SessionID, "action": "wait", "input": "0.01"})
	if wAct.Status != "acted" || len(seenActs) != 2 || seenActs[0].Locator != "#to" || seenActs[0].Input != "ctrl+a" || seenActs[1].Locator != "key:Enter" {
		t.Fatalf("indexed hotkey locator or wait failed: status=%q acts=%+v", wAct.Status, seenActs)
	}
	_, _ = callJSON(t, cs, "mark_goal", map[string]any{"session_id": hkSess.SessionID, "ok": false})

	adminURL := (&url.URL{Scheme: "https", Host: "admin.app", Path: "/dashboard"}).String()
	adminCold, _ := callJSON(t, cs, "run", map[string]any{"app": "admin.app", "url": adminURL, "goal": "open_orders"})
	adminCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": adminCold.SessionID, "action": "click", "index": 0})
	adminCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": adminCold.SessionID, "action": "click", "index": 0})
	adminDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": adminCold.SessionID})
	if adminDone.Status != "done" || len(adminDone.Recipe) != 2 {
		t.Fatalf("admin hydration teach failed: %+v", adminDone.Recipe)
	}
	decBefore = deciderCalls.Load()
	adminDrop.Store(1)
	adminW1, _ := callJSON(t, cs, "run", map[string]any{"app": "admin.app", "url": adminURL, "goal": "open_orders"})
	if adminW1.Status != "done" || adminW1.GraphSteps != 2 || adminW1.DecisionSteps != 0 || deciderCalls.Load() != decBefore || lastAdmin.Load().page != "admin_orders" {
		t.Fatalf("admin ajax post-click hydration retry failed: %+v page=%q", adminW1, lastAdmin.Load().page)
	}
	decBefore = deciderCalls.Load()
	adminDrop.Store(2)
	adminW2, _ := callJSON(t, cs, "run", map[string]any{"app": "admin.app", "url": adminURL, "goal": "open_orders"})
	adminDrop.Store(0)
	if adminW2.Status != "done" || adminW2.GraphSteps != 2 || adminW2.DecisionSteps != 0 || deciderCalls.Load() != decBefore || lastAdmin.Load().page != "admin_orders" {
		t.Fatalf("admin prev-click re-fire recovery failed: %+v page=%q", adminW2, lastAdmin.Load().page)
	}

	toolsRes, err := cs.ListTools(t.Context(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range toolsRes.Tools {
		schemaRaw, _ := json.Marshal(tl.InputSchema)
		schemaStr := string(schemaRaw)
		if tl.Name == "act" && (!strings.Contains(tl.Description, "never text") || !strings.Contains(schemaStr, "wait") || !strings.Contains(schemaStr, "never text")) {
			t.Fatalf("act schema/description missing wait or input guidance: desc=%q schema=%s", tl.Description, schemaStr)
		}
		if tl.Name == "extract" && (!strings.Contains(tl.Description, "Web pages only (not desktop apps)") || !strings.Contains(schemaStr, "default 20000, max 120000")) {
			t.Fatalf("extract description/schema missing web-only or cap note: desc=%q schema=%s", tl.Description, schemaStr)
		}
		if tl.Name == "mark_goal" && !strings.Contains(tl.Description, "need_decision") {
			t.Fatalf("mark_goal description missing teaching guidance: %q", tl.Description)
		}
	}

	opened.Store(0)
	batchShotDir := filepath.Join(tmpDir, "batch-ext-shots")
	extBatch, extBatchImg := callToolJSON[engine.ExtractResult](t, cs, "extract", map[string]any{
		"concurrency":     2,
		"urls":            []string{"https://mail.app/a", "https://mail.app/b", "https://mail.app/c", "https://mail.app/d", "https://mail.app/a"},
		"save_screenshot": batchShotDir,
	})
	if extBatchImg || len(extBatch.Items) != 5 || opened.Load() == 0 || opened.Load() > 2 || extBatch.Items[0].ScreenshotPath == "" {
		t.Fatalf("batch extract dedup + disk-only screenshots failed: %+v img=%v opened=%d", extBatch, extBatchImg, opened.Load())
	}
	if info, err := os.Stat(extBatch.Items[0].ScreenshotPath); err != nil || info.Size() == 0 {
		t.Fatalf("expected saved batch extract screenshot: err=%v info=%v", err, info)
	}
	obsShotDir := filepath.Join(tmpDir, "batch-obs-shots")
	obsBatch, obsBatchImg := callToolJSON[engine.BatchObserveResult](t, cs, "observe", map[string]any{
		"urls":            []string{"https://mail.app/a", "https://mail.app/b"},
		"save_screenshot": obsShotDir,
	})
	if obsBatchImg || len(obsBatch.Items) != 2 || obsBatch.Items[0].Result == nil || obsBatch.Items[0].ScreenshotPath == "" || obsBatch.Items[1].Result == nil {
		t.Fatalf("batch observe disk-only screenshots failed: %+v img=%v", obsBatch, obsBatchImg)
	}

	var repTypes, repSends int
	current = &fakeApp{name: "mail.app", page: "inbox", stayCompose: true, onAct: func(a driver.Action) {
		switch a.Locator {
		case "#to":
			repTypes++
		case "#send":
			repSends++
		}
	}}
	bPause, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "send_email"})
	if bPause.Status != "need_decision" || bPause.FailedStep == nil || *bPause.FailedStep != 1 {
		t.Fatalf("batch repair expected pause at step 1: %+v", bPause)
	}
	bFix, _ := callJSON(t, cs, "act", map[string]any{
		"session_id": bPause.SessionID,
		"steps": []map[string]any{
			{"action": "type", "index": 0, "input": "RF-2490", "param_slot": "recipient"},
			{"action": "click", "index": 1},
		},
	})
	if bFix.Status != "done" || repTypes != 1 || repSends != 1 || current.typedTo != "RF-2490" {
		t.Fatalf("multi-step batch repair resume failed: %+v types=%d sends=%d typed=%q", bFix, repTypes, repSends, current.typedTo)
	}

	fastURL := func(p string) string { return (&url.URL{Scheme: "https", Host: "fast.app", Path: p}).String() }
	fastRes, _ := callToolJSON[engine.ExtractResult](t, cs, "extract", map[string]any{
		"concurrency": 2,
		"max_chars":   60000,
		"urls":        []string{fastURL("/small1"), fastURL("/large"), fastURL("/small2"), fastURL("/fail")},
	})
	largeStr, _ := fastRes.Items[1].Data.(string)
	if len(fastRes.Items) != 4 || fastSettleCalls.Load() != 4 || fastObserveCalls.Load() != 0 || fastEvalErrCalls.Load() != 0 || !fastSawBudget.Load() ||
		fastRes.Items[0].Error != "" || fastRes.Items[1].Error != "" || fastRes.Items[1].Truncated || len(largeStr) != 50000 ||
		fastRes.Items[2].Error != "" || !strings.Contains(fastRes.Items[3].Error, "ERR_CONNECTION_TIMED_OUT") {
		t.Fatalf("pageSettler + per-URL timeout + fair-share batch extract failed: items=%d settle=%d obs=%d evalErr=%d budget=%v largeLen=%d largeTrunc=%v failErr=%q",
			len(fastRes.Items), fastSettleCalls.Load(), fastObserveCalls.Load(), fastEvalErrCalls.Load(), fastSawBudget.Load(), len(largeStr), fastRes.Items[1].Truncated, fastRes.Items[3].Error)
	}
	wfRes, _ := callToolJSON[engine.ExtractResult](t, cs, "extract", map[string]any{
		"concurrency": 2,
		"max_chars":   80000,
		"urls":        []string{fastURL("/small1"), fastURL("/huge1"), fastURL("/huge2")},
	})
	wfSmall, _ := wfRes.Items[0].Data.(string)
	wfHuge1, _ := wfRes.Items[1].Data.(string)
	wfHuge2, _ := wfRes.Items[2].Data.(string)
	if len(wfRes.Items) != 3 || wfRes.Items[0].Truncated || len(wfSmall) != 1000 || !wfRes.Items[1].Truncated || len(wfHuge1) != 49500 || !wfRes.Items[2].Truncated || len(wfHuge2) != 49500 {
		t.Fatalf("water-filling fair-share extract failed: small=(%d,%v) huge1=(%d,%v) huge2=(%d,%v)",
			len(wfSmall), wfRes.Items[0].Truncated, len(wfHuge1), wfRes.Items[1].Truncated, len(wfHuge2), wfRes.Items[2].Truncated)
	}

	current = &fakeApp{name: "mail.app", page: "compose"}
	tCold, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "set_title", "params": map[string]string{"title": "Initial Title"}})
	tCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": tCold.SessionID, "action": "type", "index": 0, "input": "Initial Title", "param_slot": "title"})
	tCold, _ = callJSON(t, cs, "act", map[string]any{"session_id": tCold.SessionID, "action": "click", "index": 1})
	tDone, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": tCold.SessionID})
	if tDone.Status != "done" || len(tDone.Recipe) != 2 || tDone.Recipe[0].ParamSlot != "title" {
		t.Fatalf("set_title teach failed: %+v", tDone.Recipe)
	}
	current = &fakeApp{name: "mail.app", page: "compose"}
	tBloat, _ := callJSON(t, cs, "run", map[string]any{"app": "mail.app", "goal": "set_title"})
	_, _ = callJSON(t, cs, "act", map[string]any{"session_id": tBloat.SessionID, "action": "hotkey", "input": "Tab", "resume": false})
	_, _ = callJSON(t, cs, "act", map[string]any{"session_id": tBloat.SessionID, "action": "type", "index": 0, "input": "Longer Path", "param_slot": "title", "resume": false})
	_, _ = callJSON(t, cs, "act", map[string]any{"session_id": tBloat.SessionID, "action": "click", "index": 1, "resume": false})
	tPreserved, _ := callJSON(t, cs, "mark_goal", map[string]any{"session_id": tBloat.SessionID})
	if tPreserved.Status != "done" || len(tPreserved.Recipe) != 2 {
		t.Fatalf("shorter Success>=1 recipe should not be overwritten by longer exploratory path: %+v", tPreserved.Recipe)
	}
	decBefore = deciderCalls.Load()
	current = &fakeApp{name: "mail.app", page: "compose"}
	tFuzzy, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "mail.app",
		"goal":   "set_title",
		"params": map[string]string{"other": "x", "new_title": "y"},
	})
	if tFuzzy.Status != "done" || tFuzzy.GraphSteps != 2 || tFuzzy.AgentSteps != 0 || tFuzzy.DecisionSteps != 0 || deciderCalls.Load() != decBefore || current.typedTo != "y" {
		t.Fatalf("fuzzy unique token-suffix param binding failed: %+v decCalls=%d typed=%q", tFuzzy, deciderCalls.Load()-decBefore, current.typedTo)
	}
	current = &fakeApp{name: "mail.app", page: "compose"}
	tAmbig, _ := callJSON(t, cs, "run", map[string]any{
		"app":    "mail.app",
		"goal":   "set_title",
		"params": map[string]string{"old_title": "a", "new_title": "b"},
	})
	if tAmbig.Status != "need_decision" {
		t.Fatalf("ambiguous token-suffix param should not guess: %+v", tAmbig)
	}
	_, _ = callJSON(t, cs, "mark_goal", map[string]any{"session_id": tAmbig.SessionID, "ok": false})

	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = eng.RunBatch(cancelCtx, engine.RunRequest{App: "mail.app", Goal: "send_email", URL: "https://mail.app/inbox", Browser: "safari"}, []map[string]string{{"recipient": "x1@x.io"}, {"recipient": "x2@x.io"}}, 1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected immediate context.Canceled abort, got: %v", err)
	}

	evRaw, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatal(err)
	}
	seenEvents := map[string]bool{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(evRaw)), "\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid JSONL event line %q: %v", line, err)
		}
		if name, _ := ev["event"].(string); name != "" {
			seenEvents[name] = true
		}
	}
	for _, want := range []string{"run_start", "step", "jump", "done", "batch_done"} {
		if !seenEvents[want] {
			t.Fatalf("missing telemetry event %q in %v", want, seenEvents)
		}
	}

	store.Close()
	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	dbText := string(rawDB)
	for _, secret := range []string{
		"alice@secret.com", "bob@private.io", "carol@work.org", "dan@x.io", "eva@x.io", "single@slot.io",
		"Widget Alpha", "Gadget Beta", "123-45-6789", "$412.00", "Secret email body",
		"Secret extract payload", "oct 14", "view receipt", "Compose", "Write Mail",
		"Secret Person", "Delete Account", "Sony XM5", "AirPods",
		"Organic Whole Milk", "Reduced Fat Milk", "Free Range Eggs", "Unicorn Dragonfruit",
		"a1b2c3d4e5f6a7b8", "Add 1 unit of",
		"Large Eggs", "Organic Banana", "Banana Chips", "Unicorn Fruit", "Artisan Sourdough", "Add to Basket",
		"Gamma", "Delta", "RF-2490", "Initial Title", "Longer Path",
	} {
		if strings.Contains(dbText, secret) {
			t.Fatalf("PII leaked into SQLite DB: found %q", secret)
		}
	}

	for _, tc := range []struct {
		env, prov string
		ok        func(external.Decider) bool
	}{
		{"BASETEN_API_KEY", "", func(d external.Decider) bool { _, ok := d.(*external.Baseten); return ok }},
		{"GEMINI_API_KEY", "", func(d external.Decider) bool { _, ok := d.(*external.Google); return ok }},
		{"GOOGLE_API_KEY", "", func(d external.Decider) bool { _, ok := d.(*external.Google); return ok }},
		{"GOOGLE_API_KEY", "gemini", func(d external.Decider) bool { _, ok := d.(*external.Google); return ok }},
		{"OPENAI_API_KEY", "", func(d external.Decider) bool { _, ok := d.(*external.OpenAI); return ok }},
	} {
		for _, k := range []string{"BASETEN_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "OPENAI_API_KEY"} {
			t.Setenv(k, "")
		}
		t.Setenv(tc.env, "test-key")
		if d, err := external.New(t.Context(), tc.prov, "", ""); err != nil || !tc.ok(d) {
			t.Fatalf("external.New(%q) with %s failed: d=%T err=%v", tc.prov, tc.env, d, err)
		}
	}
}
