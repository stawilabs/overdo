package business

import (
	"context"
	"fmt"
	"time"

	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

const (
	maxReviewSessionCount     = 50
	defaultReviewSessionCount = 5
	maxCalendarIDLength       = 255
)

// PreferencesService manages per-user scheduling and review settings.
type PreferencesService struct {
	prefsRepo repository.UserPreferencesRepository
}

// NewPreferencesService creates a preferences service.
func NewPreferencesService(prefsRepo repository.UserPreferencesRepository) *PreferencesService {
	return &PreferencesService{prefsRepo: prefsRepo}
}

// GetOrCreate returns the user's preferences, creating defaults on first use.
func (s *PreferencesService) GetOrCreate(ctx context.Context, userID string) (*models.UserPreferences, error) {
	return getOrCreatePreferences(ctx, s.prefsRepo, userID)
}

// PreferencesUpdate holds the fields a user may change; zero values are left unchanged.
type PreferencesUpdate struct {
	Timezone           string `json:"timezone"`
	WorkingHoursStart  string `json:"working_hours_start"`
	WorkingHoursEnd    string `json:"working_hours_end"`
	WorkingDays        []int  `json:"working_days"`
	CalendarID         string `json:"calendar_id"`
	ReviewFrequency    string `json:"review_frequency"`
	ReviewSessionCount int    `json:"review_session_count"`
}

// Update validates and applies a partial update.
func (s *PreferencesService) Update(
	ctx context.Context,
	userID string,
	u *PreferencesUpdate,
) (*models.UserPreferences, error) {
	prefs, err := getOrCreatePreferences(ctx, s.prefsRepo, userID)
	if err != nil {
		return nil, err
	}

	var fields []string
	set := func(field string, apply func()) {
		apply()
		fields = append(fields, field)
	}

	if u.Timezone != "" {
		if _, tzErr := time.LoadLocation(u.Timezone); tzErr != nil || u.Timezone == "Local" {
			return nil, invalidf("unknown timezone %q", u.Timezone)
		}
		set("timezone", func() { prefs.Timezone = u.Timezone })
	}
	if u.WorkingHoursStart != "" {
		if _, _, clockErr := parseClock(u.WorkingHoursStart); clockErr != nil {
			return nil, invalidf("working_hours_start must be HH:MM")
		}
		set("working_hours_start", func() { prefs.WorkingHoursStart = u.WorkingHoursStart })
	}
	if u.WorkingHoursEnd != "" {
		if _, _, clockErr := parseClock(u.WorkingHoursEnd); clockErr != nil {
			return nil, invalidf("working_hours_end must be HH:MM")
		}
		set("working_hours_end", func() { prefs.WorkingHoursEnd = u.WorkingHoursEnd })
	}
	if u.WorkingDays != nil {
		if len(u.WorkingDays) == 0 {
			return nil, invalidf("working_days must not be empty")
		}
		for _, d := range u.WorkingDays {
			if d < 0 || d > 7 {
				return nil, invalidf("working_days entries must be 0-7")
			}
		}
		set("working_days", func() { prefs.WorkingDays = u.WorkingDays })
	}
	if u.CalendarID != "" {
		if len(u.CalendarID) > maxCalendarIDLength {
			return nil, invalidf("calendar_id is too long")
		}
		set("calendar_id", func() { prefs.CalendarID = u.CalendarID })
	}
	if u.ReviewFrequency != "" {
		switch models.ReviewFrequency(u.ReviewFrequency) {
		case models.ReviewFrequencyWeekly, models.ReviewFrequencyAfterNSessions, models.ReviewFrequencyManual:
		default:
			return nil, invalidf("review_frequency must be weekly, after_n_sessions or manual")
		}
		set("review_frequency", func() { prefs.ReviewFrequency = models.ReviewFrequency(u.ReviewFrequency) })
	}
	if u.ReviewSessionCount != 0 {
		if u.ReviewSessionCount < 1 || u.ReviewSessionCount > maxReviewSessionCount {
			return nil, invalidf("review_session_count must be between 1 and %d", maxReviewSessionCount)
		}
		set("review_session_count", func() { prefs.ReviewSessionCount = u.ReviewSessionCount })
	}

	startH, startM, _ := parseClock(prefs.WorkingHoursStart)
	endH, endM, _ := parseClock(prefs.WorkingHoursEnd)
	if endH*60+endM <= startH*60+startM {
		return nil, invalidf("working_hours_end must be after working_hours_start")
	}

	if len(fields) > 0 {
		if _, updateErr := s.prefsRepo.Update(ctx, prefs, fields...); updateErr != nil {
			return nil, fmt.Errorf("update preferences: %w", updateErr)
		}
	}
	return prefs, nil
}

// getOrCreatePreferences returns the user's preferences, creating defaults on
// first use. A concurrent first use is resolved by the unique user_id index.
func getOrCreatePreferences(
	ctx context.Context,
	prefsRepo repository.UserPreferencesRepository,
	userID string,
) (*models.UserPreferences, error) {
	prefs, err := prefsRepo.GetByUserID(ctx, userID)
	if err == nil {
		return prefs, nil
	}
	if !repository.IsNotFound(err) {
		return nil, fmt.Errorf("get preferences: %w", err)
	}

	prefs = &models.UserPreferences{
		UserID:             userID,
		Timezone:           "UTC",
		WorkingHoursStart:  "09:00",
		WorkingHoursEnd:    "17:00",
		WorkingDays:        []int{1, 2, 3, 4, 5},
		ReviewFrequency:    models.ReviewFrequencyWeekly,
		ReviewSessionCount: defaultReviewSessionCount,
	}
	if createErr := prefsRepo.Create(ctx, prefs); createErr != nil {
		if repository.IsUniqueViolation(createErr) {
			return prefsRepo.GetByUserID(ctx, userID)
		}
		return nil, fmt.Errorf("create default preferences: %w", createErr)
	}
	return prefs, nil
}
