package business

import (
	"context"
	"fmt"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// PreferencesService manages user preferences.
type PreferencesService struct {
	prefsRepo repository.UserPreferencesRepository
}

// NewPreferencesService creates a preferences service.
func NewPreferencesService(prefsRepo repository.UserPreferencesRepository) *PreferencesService {
	return &PreferencesService{prefsRepo: prefsRepo}
}

// GetOrCreate returns user preferences, creating defaults if none exist.
func (s *PreferencesService) GetOrCreate(ctx context.Context, userID string) (*models.UserPreferences, error) {
	prefs, err := s.prefsRepo.GetByUserID(ctx, userID)
	if err == nil {
		return prefs, nil
	}

	prefs = &models.UserPreferences{
		UserID: userID,
	}
	if createErr := s.prefsRepo.Create(ctx, prefs); createErr != nil {
		return nil, fmt.Errorf("create default preferences: %w", createErr)
	}

	return prefs, nil
}

// Update modifies user preferences.
func (s *PreferencesService) Update(
	ctx context.Context,
	userID string,
	updates *PreferencesUpdate,
) (*models.UserPreferences, error) {
	prefs, err := s.GetOrCreate(ctx, userID)
	if err != nil {
		return nil, err
	}

	var fields []string

	if updates.Timezone != "" {
		prefs.Timezone = updates.Timezone
		fields = append(fields, "timezone")
	}
	if updates.WorkingHoursStart != "" {
		prefs.WorkingHoursStart = updates.WorkingHoursStart
		fields = append(fields, "working_hours_start")
	}
	if updates.WorkingHoursEnd != "" {
		prefs.WorkingHoursEnd = updates.WorkingHoursEnd
		fields = append(fields, "working_hours_end")
	}
	if updates.CalendarProvider != "" {
		prefs.CalendarProvider = updates.CalendarProvider
		fields = append(fields, "calendar_provider")
	}
	if updates.CalendarID != "" {
		prefs.CalendarID = updates.CalendarID
		fields = append(fields, "calendar_id")
	}
	if updates.ReviewFrequency != "" {
		prefs.ReviewFrequency = models.ReviewFrequency(updates.ReviewFrequency)
		fields = append(fields, "review_frequency")
	}
	if updates.ReviewSessionCount > 0 {
		prefs.ReviewSessionCount = updates.ReviewSessionCount
		fields = append(fields, "review_session_count")
	}

	if len(fields) > 0 {
		if _, updateErr := s.prefsRepo.Update(ctx, prefs, fields...); updateErr != nil {
			return nil, fmt.Errorf("update preferences: %w", updateErr)
		}
	}

	return prefs, nil
}

// PreferencesUpdate holds optional preference changes.
type PreferencesUpdate struct {
	Timezone           string
	WorkingHoursStart  string
	WorkingHoursEnd    string
	CalendarProvider   string
	CalendarID         string
	ReviewFrequency    string
	ReviewSessionCount int
}
