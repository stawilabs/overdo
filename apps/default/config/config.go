package config

import "github.com/pitabwire/frame/v2/config"

// Config holds all configuration for the Overdo service.
type Config struct {
	config.ConfigurationDefault

	// Calendar - Google.
	GoogleClientID     string `env:"GOOGLE_CLIENT_ID"`
	GoogleClientSecret string `env:"GOOGLE_CLIENT_SECRET"`
	GoogleRedirectURI  string `env:"GOOGLE_REDIRECT_URI"`

	// Calendar - Microsoft.
	MicrosoftClientID     string `env:"MICROSOFT_CLIENT_ID"`
	MicrosoftClientSecret string `env:"MICROSOFT_CLIENT_SECRET"`
	MicrosoftRedirectURI  string `env:"MICROSOFT_REDIRECT_URI"`

	// Token encryption key (32-byte hex-encoded).
	TokenEncryptionKey string `env:"TOKEN_ENCRYPTION_KEY"`

	// LLM configuration.
	AnthropicAPIKey string `env:"ANTHROPIC_API_KEY"`

	// Review defaults.
	DefaultReviewFrequency    string `env:"DEFAULT_REVIEW_FREQUENCY"     envDefault:"weekly"`
	DefaultReviewSessionCount int    `env:"DEFAULT_REVIEW_SESSION_COUNT" envDefault:"5"`

	// Scheduler defaults.
	SchedulerSearchWindowDays int `env:"SCHEDULER_SEARCH_WINDOW_DAYS" envDefault:"7"`
	SchedulerMaxSearchDays    int `env:"SCHEDULER_MAX_SEARCH_DAYS"    envDefault:"28"`
	SchedulerSlotAlignMinutes int `env:"SCHEDULER_SLOT_ALIGN_MINUTES" envDefault:"30"`
}
