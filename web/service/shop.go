package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// ---------------------------------------------------------------------------
// Telegram shop delivery (3.4.0, Zefira Telegram shop parity).
// ShopDeliver is the single "paid => account exists" path: the Stars
// handler in the bot and the TetraPay callback both end here, so a plan
// can never deliver twice-shaped accounts. TetraPay orders are tracked
// in shop_orders so the gateway callback can be matched and replayed
// safely (a repeated "paid" callback answers ok without re-minting).
// ---------------------------------------------------------------------------

// ShopDeliver creates the account a paid plan promises and returns the
// client's email. The email is derived from the buyer's Telegram id and
// the plan, so a repeat purchase tops the same account up through the
// node-provision update path instead of minting a second one.
func ShopDeliver(planId int, tgUserId int64) (string, error) {
	plan, err := (&ShopPlanService{}).Get(planId)
	if err != nil {
		return "", err
	}
	if !plan.Enable {
		return "", errors.New("plan is disabled")
	}
	email := fmt.Sprintf("tg%d_p%d@shop", tgUserId, plan.Id)
	_, err = (&InboundService{}).NodeAddClient(NodeClientCreate{
		InboundId:  plan.InboundId,
		Email:      email,
		TotalGb:    plan.TotalGb,
		ExpireDays: plan.Days,
	})
	if err != nil {
		return "", err
	}
	return email, nil
}

// TetraPayCreateInvoice opens a checkout at the configured gateway and
// records the pending order. Gateway contract: POST {base}/invoices
// with the API key as Bearer, JSON {amount, description, orderId},
// answering {"id": "...", "url": "..."}.
func TetraPayCreateInvoice(plan *model.ShopPlan, tgUserId int64) (string, error) {
	s := &SettingService{}
	base, _ := s.getString("tetraPayBaseUrl")
	key, _ := s.getString("tetraPayApiKey")
	if base == "" || key == "" {
		return "", errors.New("TetraPay gateway is not configured (Settings)")
	}
	orderRef := fmt.Sprintf("uqui-%d-%d-%d", plan.Id, tgUserId, time.Now().Unix())
	payload, _ := json.Marshal(map[string]any{
		"amount": plan.PriceTetra, "description": plan.Name, "orderId": orderRef,
		"metadata": map[string]any{"planId": plan.Id, "tgUserId": tgUserId},
	})
	req, err := http.NewRequest("POST", strings.TrimSuffix(base, "/")+"/invoices", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("TetraPay returned status %d", resp.StatusCode)
	}
	var out struct {
		Id  string `json:"id"`
		Url string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Id == "" || out.Url == "" {
		return "", errors.New("TetraPay returned an unreadable invoice")
	}
	row := &model.ShopOrder{
		PlanId: plan.Id, TgUserId: tgUserId, InvoiceId: out.Id,
		Status: "pending", CreatedAt: time.Now().UnixMilli(),
	}
	if err := database.GetDB().Create(row).Error; err != nil {
		return "", err
	}
	return out.Url, nil
}

// TetraPayMarkPaid settles one invoice: idempotent delivery.
func TetraPayMarkPaid(invoiceId string) (string, error) {
	db := database.GetDB()
	var order model.ShopOrder
	if err := db.Where("invoice_id = ?", invoiceId).First(&order).Error; err != nil {
		return "", errors.New("order not found")
	}
	if order.Status == "paid" {
		return order.Email, nil
	}
	email, err := ShopDeliver(order.PlanId, order.TgUserId)
	if err != nil {
		return "", err
	}
	err = db.Model(&model.ShopOrder{}).Where("id = ?", order.Id).Updates(map[string]any{
		"status": "paid", "email": email, "paid_at": time.Now().UnixMilli(),
	}).Error
	return email, err
}
