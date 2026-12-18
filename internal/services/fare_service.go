package services

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"taxi-mvp/internal/config"
	"taxi-mvp/internal/models"
	"taxi-mvp/internal/repositories"
	"taxi-mvp/internal/utils"
)

// fareSettingsCacheTTL bounds how long a cached fare-settings row is served
// without touching the DB. Fare settings are read on every fare calculation and
// every driver offer poll but change only on an admin action, so caching them
// removes a per-operation round-trip. An admin update invalidates the cache
// immediately (same FareService instance); the TTL is the fallback so any other
// instance still picks up a change within this window.
const fareSettingsCacheTTL = 30 * time.Second

// FareService provides fare settings (DB with config fallback) and tiered fare calculation.
type FareService struct {
	repo *repositories.FareSettingsRepo
	cfg  *config.Config

	mu       sync.RWMutex
	cached   *models.FareSettings
	cachedAt time.Time
}

// NewFareService returns a FareService.
func NewFareService(db *sql.DB, cfg *config.Config) *FareService {
	return &FareService{repo: repositories.NewFareSettingsRepo(db), cfg: cfg}
}

// GetFareSettings returns the active fare settings, served from a short-TTL cache
// when warm. If no row exists, returns (and caches) defaults from config. The
// returned pointer is a copy, so callers cannot mutate the cached value.
func (s *FareService) GetFareSettings(ctx context.Context) (*models.FareSettings, error) {
	s.mu.RLock()
	if s.cached != nil && time.Since(s.cachedAt) < fareSettingsCacheTTL {
		cp := *s.cached
		s.mu.RUnlock()
		return &cp, nil
	}
	s.mu.RUnlock()

	settings, err := s.repo.GetFareSettings(ctx)
	if err == nil {
		s.storeCache(settings)
		cp := *settings
		return &cp, nil
	}
	if err == sql.ErrNoRows && s.cfg != nil {
		// COMMISSION_PERCENT already defaults to 5 when the env var is unset or
		// unparsable (config.getEnvInt), so an explicit 0 here is a deliberate
		// "commission off" and must be honoured, matching FinishTrip and the
		// admin-editable fare_settings row. Only out-of-range values are clamped.
		pc := clampCommissionPercent(s.cfg.CommissionPercent)
		defaults := &models.FareSettings{
			ID:                1,
			BaseFare:          int64(s.cfg.StartingFee),
			Tier0_1Km:         int64(s.cfg.PricePerKm),
			Tier1_2Km:         int64(s.cfg.PricePerKm),
			Tier2PlusKm:       int64(s.cfg.PricePerKm),
			CommissionPercent: pc,
		}
		s.storeCache(defaults)
		cp := *defaults
		return &cp, nil
	}
	return nil, err
}

// clampCommissionPercent bounds a commission percentage to 0..100. 0 means
// commission is off.
func clampCommissionPercent(pc int) int {
	if pc < 0 {
		return 0
	}
	if pc > 100 {
		return 100
	}
	return pc
}

func (s *FareService) storeCache(v *models.FareSettings) {
	s.mu.Lock()
	s.cached = v
	s.cachedAt = time.Now()
	s.mu.Unlock()
}

// invalidateCache forces the next GetFareSettings to re-read from the DB. Called
// after any admin update so a fare change takes effect immediately.
func (s *FareService) invalidateCache() {
	s.mu.Lock()
	s.cached = nil
	s.mu.Unlock()
}

// CalculateFare returns the fare (rounded integer) for the given distance_km using current tiered settings.
func (s *FareService) CalculateFare(ctx context.Context, distanceKm float64) (int64, error) {
	settings, err := s.GetFareSettings(ctx)
	if err != nil {
		return 0, err
	}
	return utils.CalculateFareTiered(
		float64(settings.BaseFare),
		float64(settings.Tier0_1Km),
		float64(settings.Tier1_2Km),
		float64(settings.Tier2PlusKm),
		distanceKm,
	), nil
}

// UpdateBaseFare updates base_fare. updatedBy is the admin telegram user id.
func (s *FareService) UpdateBaseFare(ctx context.Context, value int64, updatedBy int64) (int64, error) {
	v, err := s.repo.UpdateBaseFare(ctx, value, updatedBy)
	s.invalidateCache()
	return v, err
}

// UpdateTier0To1 updates tier_0_1_km.
func (s *FareService) UpdateTier0To1(ctx context.Context, value int64, updatedBy int64) (int64, error) {
	v, err := s.repo.UpdateTier0To1(ctx, value, updatedBy)
	s.invalidateCache()
	return v, err
}

// UpdateTier1To2 updates tier_1_2_km.
func (s *FareService) UpdateTier1To2(ctx context.Context, value int64, updatedBy int64) (int64, error) {
	v, err := s.repo.UpdateTier1To2(ctx, value, updatedBy)
	s.invalidateCache()
	return v, err
}

// UpdateTier2Plus updates tier_2_plus_km.
func (s *FareService) UpdateTier2Plus(ctx context.Context, value int64, updatedBy int64) (int64, error) {
	v, err := s.repo.UpdateTier2Plus(ctx, value, updatedBy)
	s.invalidateCache()
	return v, err
}

// UpdateCommissionPercent updates commission_percent (0-100). updatedBy is the admin telegram user id.
func (s *FareService) UpdateCommissionPercent(ctx context.Context, value int, updatedBy int64) (int64, error) {
	v, err := s.repo.UpdateCommissionPercent(ctx, value, updatedBy)
	s.invalidateCache()
	return v, err
}
