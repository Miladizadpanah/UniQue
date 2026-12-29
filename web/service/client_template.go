package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/util/common"

	"github.com/google/uuid"
)

// ClientTemplateService owns client templates: named presets (data limit,
// expiry duration, limits) that clients are minted from, the PasarGuard
// UserTemplate idea mapped onto UniQue's Client fields. Creating from a
// template rides the SAME write path as the node API (NodeAddClient):
// credential minted per protocol, entry spliced into the inbound's
// settings, accounts mirror synced, restart flagged when the core could
// not hot-apply — so a template-created client is indistinguishable from
// any other client on every page.
type ClientTemplateService struct{}

// TemplateInboundFailure is one inbound a create/apply could not reach,
// kept per-inbound so a bulk run reports partial success honestly instead
// of failing the whole batch on the first bad target.
type TemplateInboundFailure struct {
	InboundId int    `json:"inboundId"`
	Error     string `json:"error"`
}

// TemplateCreateResult reports where a minted client landed.
type TemplateCreateResult struct {
	Email   string                   `json:"email"`
	Created []int                    `json:"created"`
	Failed  []TemplateInboundFailure `json:"failed"`
}

// TemplateBulkResult aggregates a bulk mint.
type TemplateBulkResult struct {
	Created []string                 `json:"created"`
	Failed  []TemplateInboundFailure `json:"failed"`
}

// normalizeTemplateInboundIds validates and re-marshals the template's
// default-target list. Empty means "no defaults" (`[]`).
func normalizeTemplateInboundIds(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "[]", nil
	}
	var ids []int
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return "", common.NewError("inboundIds must be a JSON array of inbound ids: ", err.Error())
	}
	out, err := json.Marshal(ids)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// TemplateInboundIds decodes a template's default targets (empty when the
// stored value is missing or malformed — a template must stay usable even
// if its list was hand-edited into nonsense).
func (s *ClientTemplateService) TemplateInboundIds(tpl *model.ClientTemplate) []int {
	var ids []int
	_ = json.Unmarshal([]byte(strings.TrimSpace(tpl.InboundIds)), &ids)
	return ids
}

var validTrafficResets = map[string]bool{
	"": true, "never": true, "daily": true, "weekly": true, "monthly": true,
}

func validateClientTemplate(tpl *model.ClientTemplate) error {
	tpl.Name = strings.TrimSpace(tpl.Name)
	if tpl.Name == "" {
		return common.NewError("template name is required")
	}
	if !validTrafficResets[tpl.TrafficReset] {
		return common.NewError("trafficReset must be one of: never, daily, weekly, monthly")
	}
	if tpl.DataLimit < 0 || tpl.ExpireDuration < 0 {
		return common.NewError("data limit and expiry duration cannot be negative")
	}
	ids, err := normalizeTemplateInboundIds(tpl.InboundIds)
	if err != nil {
		return err
	}
	tpl.InboundIds = ids
	tpl.UsernamePrefix = strings.TrimSpace(tpl.UsernamePrefix)
	tpl.UsernameSuffix = strings.TrimSpace(tpl.UsernameSuffix)
	return nil
}

// List returns every template, newest name order is the caller's choice —
// the panel lists them as stored (id order reads like creation order).
func (s *ClientTemplateService) List() ([]model.ClientTemplate, error) {
	var rows []model.ClientTemplate
	err := database.GetDB().Order("id ASC").Find(&rows).Error
	if rows == nil {
		rows = []model.ClientTemplate{}
	}
	return rows, err
}

// Get loads one template by id.
func (s *ClientTemplateService) Get(id int) (*model.ClientTemplate, error) {
	var tpl model.ClientTemplate
	if err := database.GetDB().First(&tpl, id).Error; err != nil {
		return nil, common.NewError("client template not found: ", id)
	}
	return &tpl, nil
}

// Create inserts a template. The name must be unique — pickers address
// templates by name, so a silent duplicate would be ambiguous forever.
func (s *ClientTemplateService) Create(tpl *model.ClientTemplate) error {
	if err := validateClientTemplate(tpl); err != nil {
		return err
	}
	var clash int64
	database.GetDB().Model(&model.ClientTemplate{}).Where("name = ?", tpl.Name).Count(&clash)
	if clash > 0 {
		return common.NewError("a client template named ", tpl.Name, " already exists")
	}
	return database.GetDB().Create(tpl).Error
}

// Update rewrites one template from the posted values (zero values are
// writes here: clearing a field is a legitimate edit).
func (s *ClientTemplateService) Update(tpl *model.ClientTemplate) error {
	if err := validateClientTemplate(tpl); err != nil {
		return err
	}
	existing, err := s.Get(tpl.Id)
	if err != nil {
		return err
	}
	var clash int64
	database.GetDB().Model(&model.ClientTemplate{}).
		Where("name = ? AND id <> ?", tpl.Name, tpl.Id).Count(&clash)
	if clash > 0 {
		return common.NewError("a client template named ", tpl.Name, " already exists")
	}
	tpl.CreatedAt = existing.CreatedAt
	return database.GetDB().Save(tpl).Error
}

// Delete removes one template. Clients minted from it are untouched — a
// template is a preset, not a parent row.
func (s *ClientTemplateService) Delete(id int) error {
	if _, err := s.Get(id); err != nil {
		return err
	}
	return database.GetDB().Delete(&model.ClientTemplate{}, id).Error
}

// templateExpiryMs resolves the template's duration into the model's
// millisecond deadline. Zero duration means "never expires" (0).
func templateExpiryMs(tpl *model.ClientTemplate) int64 {
	if tpl.ExpireDuration <= 0 {
		return 0
	}
	return time.Now().Add(time.Duration(tpl.ExpireDuration) * time.Second).UnixMilli()
}

// templateUsername resolves the identity for one mint: an explicit email
// wins; otherwise prefix(+number)+suffix from the template.
func templateUsername(tpl *model.ClientTemplate, email string, number *int) string {
	if e := strings.TrimSpace(email); e != "" {
		return e
	}
	name := tpl.UsernamePrefix
	if number != nil {
		name += fmt.Sprint(*number)
	}
	return name + tpl.UsernameSuffix
}

// resolveTargets picks the inbound set for a create: the caller's list
// when given, else the template's defaults.
func (s *ClientTemplateService) resolveTargets(tpl *model.ClientTemplate, inboundIds []int) []int {
	if len(inboundIds) > 0 {
		return inboundIds
	}
	return s.TemplateInboundIds(tpl)
}

// createOnInbound mints the client on ONE inbound: the NodeAddClient
// splice, with the template's plan in place of the hub's. firstLanding
// distinguishes the first target (panel-wide uniqueness is asserted)
// from later ones (the same account joining its remaining inbounds).
func (s *ClientTemplateService) createOnInbound(inbound *model.Inbound, tpl *model.ClientTemplate, email string, firstLanding bool) error {
	if !inbound.Enable {
		return common.NewError("inbound ", inbound.Id, " is disabled")
	}
	if !nodeMintable(inbound.Protocol) {
		return common.NewError("protocol ", inbound.Protocol, " cannot mint a credential from a template")
	}
	isvc := &InboundService{}
	current, err := isvc.GetClients(inbound)
	if err != nil {
		return err
	}
	for i := range current {
		if sameEmail(current[i].Email, email) {
			return common.NewError("email ", email, " already exists on this inbound")
		}
	}
	if firstLanding {
		// Panel-wide uniqueness, asserted here rather than by the strict
		// add form: that form expects only the NEW entries in the posted
		// settings and reads the stored clients this splice carries along
		// as duplicates. The allowing form below is the shape the splice
		// was built for (NodeAddClient's path).
		if existEmail, cerr := isvc.checkEmailsExistForClients([]model.Client{{Email: email}}); cerr != nil {
			return cerr
		} else if existEmail != "" {
			return duplicateEmailError(existEmail, isvc.emailHolders(existEmail)...)
		}
	}

	cred := isvc.generateRandomCredential(inbound.Protocol)
	client := model.Client{
		Email:           email,
		Enable:          tpl.Enable,
		TotalGB:         tpl.DataLimit,
		ExpiryTime:      templateExpiryMs(tpl),
		LimitIP:         tpl.LimitIP,
		LimitHwid:       tpl.LimitHwid,
		TrafficReset:    tpl.TrafficReset,
		TrafficResetDay: tpl.TrafficResetDay,
		ResetWeekday:    tpl.ResetWeekday,
		ResetMax:        tpl.ResetMax,
		Group:           tpl.Group,
		Comment:         tpl.Comment,
		TgID:            tpl.TgID,
	}
	entry := map[string]any{"email": email, "enable": tpl.Enable}
	fallback := cred
	if inbound.Protocol == model.TUIC {
		fallback = strings.ReplaceAll(uuid.NewString(), "-", "")
	}
	isvc.applyPlanCredential(inbound, &client, entry, NodeClientPlan{}, fallback)
	if inbound.Protocol == model.VLESS && client.Flow == "" {
		// Mirrors NodeAddClient: a VLESS account without a flow on a
		// Reality/TLS inbound cannot carry traffic.
		client.Flow = "xtls-rprx-vision"
		entry["flow"] = client.Flow
	}
	if client.TotalGB > 0 {
		entry["totalGB"] = client.TotalGB
	}
	if client.ExpiryTime > 0 {
		entry["expiryTime"] = client.ExpiryTime
	}
	if tpl.LimitIP > 0 {
		entry["limitIp"] = tpl.LimitIP
	}
	if tpl.LimitHwid > 0 {
		entry["limitHwid"] = tpl.LimitHwid
	}
	if tpl.TrafficReset != "" {
		entry["trafficReset"] = tpl.TrafficReset
	}
	if tpl.TrafficResetDay > 0 {
		entry["trafficResetDay"] = tpl.TrafficResetDay
	}
	if tpl.ResetWeekday > 0 {
		entry["resetWeekday"] = tpl.ResetWeekday
	}
	if tpl.ResetMax > 0 {
		entry["resetMax"] = tpl.ResetMax
	}
	if tpl.Group != "" {
		entry["group"] = tpl.Group
	}
	if tpl.Comment != "" {
		entry["comment"] = tpl.Comment
	}
	if tpl.TgID > 0 {
		entry["tgId"] = tpl.TgID
	}

	var settings map[string]any
	if err := json.Unmarshal([]byte(dedupeStoredClientEntries(inbound.Settings)), &settings); err != nil {
		return common.NewError("inbound settings are not valid json: ", err.Error())
	}
	clients, _ := settings["clients"].([]any)
	settings["clients"] = append(clients, entry)
	newSettings, err := json.Marshal(settings)
	if err != nil {
		return err
	}

	payload := &model.Inbound{Id: inbound.Id, Settings: string(newSettings)}
	needRestart, err := isvc.AddInboundClientAllowingOtherInbounds(payload)
	if err != nil {
		return err
	}
	if needRestart {
		(&XrayService{}).SetToNeedRestart()
	}
	if err := (&AccountService{}).SyncInboundAccounts(database.GetDB(), inbound.Id); err != nil {
		logger.Warning("mirroring template-created client ", email, " on inbound ", inbound.Id, ": ", err)
	}
	return nil
}

// CreateClientFromTemplate mints ONE client from a template onto the
// named inbounds (or the template's defaults). Partial success is a
// result, not an error: every target's outcome is reported.
func (s *ClientTemplateService) CreateClientFromTemplate(tplId int, email string, inboundIds []int) (TemplateCreateResult, error) {
	tpl, err := s.Get(tplId)
	if err != nil {
		return TemplateCreateResult{}, err
	}
	email = templateUsername(tpl, email, nil)
	if email == "" {
		return TemplateCreateResult{}, common.NewError("email is required (the template has no username prefix/suffix to generate one from)")
	}
	targets := s.resolveTargets(tpl, inboundIds)
	if len(targets) == 0 {
		return TemplateCreateResult{}, common.NewError("no target inbounds: name some, or set defaults on the template")
	}
	res := TemplateCreateResult{Email: email}
	isvc := &InboundService{}
	landed := false
	for _, id := range targets {
		inbound, gerr := isvc.GetInbound(id)
		if gerr != nil {
			res.Failed = append(res.Failed, TemplateInboundFailure{InboundId: id, Error: "inbound not found"})
			continue
		}
		// The first successful landing claims the panel-wide identity;
		// later memberships ride the allowing form (same rule as a
		// hand-made multi-inbound account).
		if cerr := s.createOnInbound(inbound, tpl, email, !landed); cerr != nil {
			res.Failed = append(res.Failed, TemplateInboundFailure{InboundId: id, Error: cerr.Error()})
			continue
		}
		landed = true
		res.Created = append(res.Created, id)
	}
	if len(res.Created) == 0 && len(res.Failed) > 0 {
		return res, common.NewError(res.Failed[0].Error)
	}
	return res, nil
}

// BulkCreateFromTemplate mints count clients, usernames numbered from
// startNumber between the template's prefix and suffix. Capped so one
// request cannot mint an unbounded batch by accident.
func (s *ClientTemplateService) BulkCreateFromTemplate(tplId, count, startNumber int, inboundIds []int) (TemplateBulkResult, error) {
	tpl, err := s.Get(tplId)
	if err != nil {
		return TemplateBulkResult{}, err
	}
	if count <= 0 {
		return TemplateBulkResult{}, common.NewError("count must be positive")
	}
	if count > 500 {
		return TemplateBulkResult{}, common.NewError("count is capped at 500 per bulk create")
	}
	if tpl.UsernamePrefix == "" && tpl.UsernameSuffix == "" {
		return TemplateBulkResult{}, common.NewError("bulk create needs a username prefix or suffix on the template to number from")
	}
	res := TemplateBulkResult{}
	for i := 0; i < count; i++ {
		n := startNumber + i
		res1, cerr := s.CreateClientFromTemplate(tplId, templateUsername(tpl, "", &n), inboundIds)
		if cerr != nil {
			res.Failed = append(res.Failed, TemplateInboundFailure{InboundId: -1, Error: res1.Email + ": " + cerr.Error()})
			continue
		}
		res.Created = append(res.Created, res1.Email)
		res.Failed = append(res.Failed, res1.Failed...)
	}
	return res, nil
}

// InboundIdsForEmail lists the inbounds serving an account, read from
// the accounts layer (the same mirror the Clients page lists from).
func (s *ClientTemplateService) InboundIdsForEmail(email string) ([]int, error) {
	var acct model.Account
	if err := database.GetDB().Where("LOWER(email) = LOWER(?)", strings.TrimSpace(email)).First(&acct).Error; err != nil {
		return nil, common.NewError("no account with email ", email)
	}
	var links []model.AccountInbound
	if err := database.GetDB().Where("account_id = ?", acct.Id).Find(&links).Error; err != nil {
		return nil, err
	}
	ids := make([]int, 0, len(links))
	for _, l := range links {
		ids = append(ids, l.InboundId)
	}
	return ids, nil
}

// ApplyToClient rewrites an existing client's plan fields from the
// template on EVERY inbound serving it. The stored settings entry is
// patched at the JSON level so per-protocol credential keys the form
// never sees survive verbatim; only the plan keys move.
func (s *ClientTemplateService) ApplyToClient(tplId int, email string) (int, error) {
	tpl, err := s.Get(tplId)
	if err != nil {
		return 0, err
	}
	email = strings.TrimSpace(email)
	if email == "" {
		return 0, common.NewError("email is required")
	}
	ids, err := s.InboundIdsForEmail(email)
	if err != nil {
		return 0, err
	}
	isvc := &InboundService{}
	updated := 0
	for _, id := range ids {
		inbound, gerr := isvc.GetInbound(id)
		if gerr != nil {
			continue
		}
		patched, identity, ok := patchEntryWithTemplate(inbound, tpl, email)
		if !ok {
			continue
		}
		settingsJSON, merr := json.Marshal(map[string]any{"clients": []any{patched}})
		if merr != nil {
			return updated, merr
		}
		needRestart, uerr := isvc.UpdateInboundClient(&model.Inbound{Id: id, Settings: string(settingsJSON)}, identity)
		if uerr != nil {
			logger.Warning("applying template to ", email, " on inbound ", id, ": ", uerr)
			continue
		}
		if needRestart {
			(&XrayService{}).SetToNeedRestart()
		}
		if serr := (&AccountService{}).SyncInboundAccounts(database.GetDB(), id); serr != nil {
			logger.Warning("syncing template-applied client ", email, " on inbound ", id, ": ", serr)
		}
		updated++
	}
	if updated == 0 {
		return 0, common.NewError("client ", email, " was not found on any serviced inbound")
	}
	return updated, nil
}

// patchEntryWithTemplate finds the client's stored entry in an inbound's
// settings and overwrites its plan keys from the template. Returns the
// patched entry (a JSON object map, credential keys untouched) and the
// identity string UpdateInboundClient addresses it by.
func patchEntryWithTemplate(inbound *model.Inbound, tpl *model.ClientTemplate, email string) (map[string]any, string, bool) {
	var settings map[string]any
	if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
		return nil, "", false
	}
	raw, _ := settings["clients"].([]any)
	var entry map[string]any
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			if e, _ := m["email"].(string); sameEmail(e, email) {
				entry = m
				break
			}
		}
	}
	if entry == nil {
		return nil, "", false
	}
	entry["totalGB"] = tpl.DataLimit
	entry["expiryTime"] = templateExpiryMs(tpl)
	entry["limitIp"] = tpl.LimitIP
	entry["limitHwid"] = tpl.LimitHwid
	entry["trafficReset"] = tpl.TrafficReset
	entry["trafficResetDay"] = tpl.TrafficResetDay
	entry["resetWeekday"] = tpl.ResetWeekday
	entry["resetMax"] = tpl.ResetMax
	entry["enable"] = tpl.Enable
	if tpl.Group != "" {
		entry["group"] = tpl.Group
	}
	if tpl.Comment != "" {
		entry["comment"] = tpl.Comment
	}
	if tpl.TgID > 0 {
		entry["tgId"] = tpl.TgID
	}
	identity := email
	if current, err := (&InboundService{}).GetClients(inbound); err == nil {
		for i := range current {
			if sameEmail(current[i].Email, email) {
				identity = clientIdentity(inbound.Protocol, current[i])
				break
			}
		}
	}
	if identity == "" {
		identity = email
	}
	return entry, identity, true
}
