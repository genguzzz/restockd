package engine

import (
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
)

// phantomHold 「假有货」商品暂停自动锁单的最长时间；期间观测到补货（先售罄再上架）就提前恢复。
const phantomHold = 2 * time.Hour

// phantomStock 站点目录显示有货、结算却报缺货的商品（如 Cloudnium 卡片一直显示可买，结算不生成订单）：
// 每轮轮询都会重新触发锁单，失败通知每分钟一条。记下后暂停这些商品的自动锁单，直到真正补货或超时。
// 只在内存里，重启后最多再试一次。
type phantomStock struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func phantomKey(siteID, productID string) string { return siteID + "\x00" + productID }

// mark 结算报缺货后调用。
func (p *phantomStock) mark(siteID, productID string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.until[phantomKey(siteID, productID)] = now.Add(phantomHold)
}

// held 商品是否仍在暂停期。
func (p *phantomStock) held(siteID, productID string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := phantomKey(siteID, productID)
	until, ok := p.until[key]
	if ok && !now.Before(until) {
		delete(p.until, key)
		return false
	}
	return ok
}

// release 观测到补货 / 售罄（库存真的变了）时解除暂停。
func (p *phantomStock) release(siteID string, changes []domain.Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, change := range changes {
		if change.Type == domain.EventRestock || change.Type == domain.EventSoldOut {
			delete(p.until, phantomKey(siteID, change.ProductID))
		}
	}
}
