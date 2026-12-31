package service

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	tu "github.com/mymmrac/telego/telegoutil"
)

// ---------------------------------------------------------------------------
// Telegram shop (3.4.0, Zefira Telegram shop parity): the panel's bot
// sells the plans the operator defined on the Features page.
//   /shop            list enabled plans
//   /buy <id>        pay with Telegram Stars (invoice in this chat)
//   /buy_tetra <id>  pay via TetraPay (payment link)
// A successful payment delivers through ShopDeliver and the buyer gets
// their subscription links in this chat.
// ---------------------------------------------------------------------------

func shopEnabled() bool {
	s := &SettingService{}
	on, _ := s.getBool("tgShopEnable")
	return on
}

func formatGbPlan(bytes int64) string {
	if bytes <= 0 {
		return "unlimited"
	}
	return fmt.Sprintf("%.0f GB", float64(bytes)/(1024*1024*1024))
}

// HandleShopCommand lists the shop catalogue.
func (t *Tgbot) HandleShopCommand(chatId int64) {
	if !shopEnabled() {
		t.SendMsgToTgbot(chatId, "The shop is disabled.")
		return
	}
	plans, err := (&ShopPlanService{}).ListEnabled()
	if err != nil || len(plans) == 0 {
		t.SendMsgToTgbot(chatId, "No plans are on sale right now.")
		return
	}
	var b strings.Builder
	b.WriteString("🛒 Shop plans:\n")
	for _, p := range plans {
		fmt.Fprintf(&b, "\n#%d %s — %s, %d days", p.Id, p.Name, formatGbPlan(p.TotalGb), p.Days)
		if p.PriceStars > 0 {
			fmt.Fprintf(&b, " — ⭐ %d", p.PriceStars)
		}
		if p.PriceTetra > 0 {
			fmt.Fprintf(&b, " — TetraPay")
		}
		if p.Description != "" {
			fmt.Fprintf(&b, "\n   %s", p.Description)
		}
	}
	b.WriteString("\n\nBuy with Stars: /buy <id>\nBuy with TetraPay: /buy_tetra <id>")
	t.SendMsgToTgbot(chatId, b.String())
}

// HandleBuyCommand sends a Telegram Stars invoice for one plan.
func (t *Tgbot) HandleBuyCommand(chatId, fromId int64, arg string) {
	if !shopEnabled() {
		t.SendMsgToTgbot(chatId, "The shop is disabled.")
		return
	}
	id, err := strconv.Atoi(strings.TrimSpace(arg))
	if err != nil {
		t.SendMsgToTgbot(chatId, "Usage: /buy <plan id> (see /shop)")
		return
	}
	plan, err := (&ShopPlanService{}).Get(id)
	if err != nil || !plan.Enable {
		t.SendMsgToTgbot(chatId, "Plan not found.")
		return
	}
	if plan.PriceStars <= 0 {
		t.SendMsgToTgbot(chatId, "This plan is not sold for Stars. Try /buy_tetra "+arg)
		return
	}
	if bot == nil {
		return
	}
	_, err = bot.SendInvoice(context.Background(), &telego.SendInvoiceParams{
		ChatID:        tu.ID(chatId),
		Title:         plan.Name,
		Description:   fmt.Sprintf("%s, %d days", formatGbPlan(plan.TotalGb), plan.Days),
		Payload:       fmt.Sprintf("shop:%d:%d", plan.Id, fromId),
		Currency:      "XTR", // Telegram Stars
		Prices:        []telego.LabeledPrice{{Label: plan.Name, Amount: plan.PriceStars}},
		StartParameter: fmt.Sprintf("shop-%d", plan.Id),
	})
	if err != nil {
		t.SendMsgToTgbot(chatId, "Could not open the invoice, try again later.")
	}
}

// HandleBuyTetraCommand opens a TetraPay checkout for one plan.
func (t *Tgbot) HandleBuyTetraCommand(chatId, fromId int64, arg string) {
	if !shopEnabled() {
		t.SendMsgToTgbot(chatId, "The shop is disabled.")
		return
	}
	id, err := strconv.Atoi(strings.TrimSpace(arg))
	if err != nil {
		t.SendMsgToTgbot(chatId, "Usage: /buy_tetra <plan id> (see /shop)")
		return
	}
	plan, err := (&ShopPlanService{}).Get(id)
	if err != nil || !plan.Enable {
		t.SendMsgToTgbot(chatId, "Plan not found.")
		return
	}
	if plan.PriceTetra <= 0 {
		t.SendMsgToTgbot(chatId, "This plan is not sold via TetraPay. Try /buy "+arg)
		return
	}
	url, err := TetraPayCreateInvoice(plan, fromId)
	if err != nil {
		t.SendMsgToTgbot(chatId, "Payment could not be started: "+err.Error())
		return
	}
	t.SendMsgToTgbot(chatId, "💳 Pay here: "+url+"\nYour account is delivered to this chat as soon as the payment lands.")
}

// HandleShopPayment delivers a paid Stars invoice.
func (t *Tgbot) HandleShopPayment(chatId int64, payload string, fromId int64) {
	parts := strings.Split(payload, ":")
	if len(parts) != 3 || parts[0] != "shop" {
		return
	}
	planId, err := strconv.Atoi(parts[1])
	if err != nil {
		return
	}
	email, err := ShopDeliver(planId, fromId)
	if err != nil {
		t.SendMsgToTgbot(chatId, "Payment received but delivery failed: "+err.Error()+" — contact the admin.")
		return
	}
	t.SendMsgToTgbot(chatId, "✅ Payment complete! Your account: "+email)
	t.sendClientSubLinks(chatId, email)
	_ = time.Now()
}
