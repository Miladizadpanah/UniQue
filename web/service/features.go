package service

import (
	"errors"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// ---------------------------------------------------------------------------
// Client templates + Telegram shop plans (3.4.0, Zefira parity).
// Small CRUD services; the controller and the seller bot sit on top.
// ---------------------------------------------------------------------------

type ClientTemplateService struct{}

func (s *ClientTemplateService) List() ([]model.ClientTemplate, error) {
	var rows []model.ClientTemplate
	err := database.GetDB().Order("id desc").Find(&rows).Error
	return rows, err
}

func (s *ClientTemplateService) Save(t *model.ClientTemplate) (*model.ClientTemplate, error) {
	t.Name = strings.TrimSpace(t.Name)
	if t.Name == "" {
		return nil, errors.New("template name is required")
	}
	if t.TotalGb < 0 || t.ExpiryDays < 0 || t.LimitIp < 0 {
		return nil, errors.New("template values must not be negative")
	}
	db := database.GetDB()
	var count int64
	q := db.Model(&model.ClientTemplate{}).Where("name = ?", t.Name)
	if t.Id > 0 {
		q = q.Where("id <> ?", t.Id)
	}
	q.Count(&count)
	if count > 0 {
		return nil, errors.New("a template with this name already exists")
	}
	if t.Id == 0 {
		t.CreatedAt = time.Now().UnixMilli()
		err := db.Create(t).Error
		return t, err
	}
	var old model.ClientTemplate
	if err := db.First(&old, t.Id).Error; err != nil {
		return nil, errors.New("template not found")
	}
	t.CreatedAt = old.CreatedAt
	err := db.Save(t).Error
	return t, err
}

func (s *ClientTemplateService) Delete(id int) error {
	return database.GetDB().Delete(&model.ClientTemplate{}, id).Error
}

// ---------------------------------------------------------------------------

type ShopPlanService struct{}

func (s *ShopPlanService) List() ([]model.ShopPlan, error) {
	var rows []model.ShopPlan
	err := database.GetDB().Order("id desc").Find(&rows).Error
	return rows, err
}

// ListEnabled is what the seller bot offers.
func (s *ShopPlanService) ListEnabled() ([]model.ShopPlan, error) {
	var rows []model.ShopPlan
	err := database.GetDB().Where("enable = ?", true).Order("id asc").Find(&rows).Error
	return rows, err
}

func (s *ShopPlanService) Get(id int) (*model.ShopPlan, error) {
	var p model.ShopPlan
	if err := database.GetDB().First(&p, id).Error; err != nil {
		return nil, errors.New("plan not found")
	}
	return &p, nil
}

func (s *ShopPlanService) Save(p *model.ShopPlan) (*model.ShopPlan, error) {
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		return nil, errors.New("plan name is required")
	}
	if p.Days <= 0 {
		p.Days = 30
	}
	if p.TotalGb < 0 || p.PriceStars < 0 || p.PriceTetra < 0 {
		return nil, errors.New("plan values must not be negative")
	}
	if p.InboundId <= 0 {
		return nil, errors.New("plan must pick an inbound to deliver on")
	}
	db := database.GetDB()
	var count int64
	q := db.Model(&model.ShopPlan{}).Where("name = ?", p.Name)
	if p.Id > 0 {
		q = q.Where("id <> ?", p.Id)
	}
	q.Count(&count)
	if count > 0 {
		return nil, errors.New("a plan with this name already exists")
	}
	if p.Id == 0 {
		p.CreatedAt = time.Now().UnixMilli()
		err := db.Create(p).Error
		return p, err
	}
	var old model.ShopPlan
	if err := db.First(&old, p.Id).Error; err != nil {
		return nil, errors.New("plan not found")
	}
	p.CreatedAt = old.CreatedAt
	err := db.Save(p).Error
	return p, err
}

func (s *ShopPlanService) Delete(id int) error {
	return database.GetDB().Delete(&model.ShopPlan{}, id).Error
}
