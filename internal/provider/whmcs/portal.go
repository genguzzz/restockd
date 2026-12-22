package whmcs

import (
	"regexp"
	"strconv"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// portalBadge 自研前台（SixtyNet 2026-12 改版：/plans/<组> + /account/ 客户区）商品卡片上的库存徽标。
// data-stock-pid 仍是 WHMCS 的 pid，商品 ID 与改版前一致。
const portalBadge = "[data-stock-pid]"

var portalQtyPattern = regexp.MustCompile(`\d+`)

// parsePortalGroup 解析自研前台的商品组页。
func (p *Provider) parsePortalGroup(doc *goquery.Document, group, pageURL string, now time.Time) []domain.Product {
	category := parseGroupTitle(doc, group)
	var products []domain.Product
	doc.Find("article.plan").Each(func(_ int, card *goquery.Selection) {
		badge := card.Find(portalBadge).First()
		pid := badge.AttrOr("data-stock-pid", "")
		name := htmlutil.CleanText(card.Find("h2, h3").First().Text())
		if pid == "" || name == "" {
			return
		}
		product := domain.Product{ID: pid, Name: name, Group: group, Category: []string{category}, FetchedAt: now, URL: pageURL}
		product.Prices = p.parsePrices(card)
		product.Specs = parseSpecs(card)
		location := product.Specs.Location
		if location == "" {
			product.Specs.Location = p.location
		}
		product.Region = htmlutil.NormalizeRegion(location, name, category, p.location, group)
		product.Line = htmlutil.InferLine(name, category, product.Specs.IPType, location, p.location, group)
		product.Stock = portalStock(badge)
		if href := card.Find("[data-order-pid]").First().AttrOr("href", ""); href != "" {
			product.URL = htmlutil.Resolve(pageURL, href)
		}
		products = append(products, product)
	})
	return products
}

// portalStock 只看徽标：卡片里「下单」与「售罄」两个按钮总是同时存在，靠 hidden 切换，不能按文字判断。
func portalStock(badge *goquery.Selection) domain.Stock {
	text := htmlutil.CleanText(badge.Text())
	switch badge.AttrOr("data-state", "") {
	case "out":
		zero := 0
		return domain.Stock{Status: domain.StockOut, Qty: &zero, Reason: text}
	case "in":
		stock := domain.Stock{Status: domain.StockIn}
		// 开了库存控制的商品显示「3 left」，否则只有「Available」。
		if qty, err := strconv.Atoi(portalQtyPattern.FindString(text)); err == nil && qty > 0 {
			stock.Qty = &qty
		}
		return stock
	}
	return domain.Stock{Status: domain.StockUnknown, Reason: text}
}
