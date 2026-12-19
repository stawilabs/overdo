package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/pitabwire/frame/v3/config"
)

const (
	tokenEncryptionKeyBytes = 32
	minStateSecretBytes     = 32
)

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

	// TokenEncryptionKey encrypts calendar OAuth tokens at rest (32-byte hex-encoded).
	TokenEncryptionKey string `env:"TOKEN_ENCRYPTION_KEY"`

	// OAuthStateSecret signs the calendar OAuth "state" parameter (hex-encoded, >= 32 bytes).
	OAuthStateSecret string `env:"OAUTH_STATE_SECRET"`
	// OAuthStateTTL bounds how long a calendar connect link stays valid.
	OAuthStateTTL time.Duration `env:"OAUTH_STATE_TTL" envDefault:"15m"`

	// LLM configuration. Any OpenAI-compatible Chat Completions endpoint works.
	LLMAPIKey  string `env:"LLM_API_KEY"`
	LLMBaseURL string `env:"LLM_BASE_URL"` // empty → https://api.openai.com/v1
	// LLMModel is used for proposals and reviews.
	LLMModel string `env:"LLM_MODEL"`
	// LLMFastModel is used for encouragement; defaults to LLMModel.
	LLMFastModel string `env:"LLM_FAST_MODEL"`
	// LLMRequestTimeout is the client-level timeout for one LLM call.
	LLMRequestTimeout time.Duration `env:"LLM_REQUEST_TIMEOUT" envDefault:"45s"`
	// LLMMaxRetries is the SDK retry count for transient LLM failures.
	LLMMaxRetries int `env:"LLM_MAX_RETRIES" envDefault:"2"`
	// LLMJSONMode requests response_format=json_object. Disable for endpoints that reject it.
	LLMJSONMode bool `env:"LLM_JSON_MODE" envDefault:"true"`

	// LLMDailyCallsPerUser caps LLM calls per user per UTC day, however they
	// arrive. Nil means unset; read it through DailyLLMCalls.
	LLMDailyCallsPerUser *int `env:"LLM_DAILY_CALLS_PER_USER"`

	// Conversations: Overdo talks to people only through the notification service.
	ConversationsEnabled bool `env:"CONVERSATIONS_ENABLED" envDefault:"false"`
	// NotificationServiceURI is the notification service address.
	NotificationServiceURI string `env:"NOTIFICATION_SERVICE_URI"`
	// NotificationHTTPTimeout is the client-level timeout of every notification call.
	NotificationHTTPTimeout time.Duration `env:"NOTIFICATION_HTTP_TIMEOUT" envDefault:"10s"`
	// ChannelRoutes maps a channel to its notification route: "chat=overdo-chat,sms=overdo-sms".
	ChannelRoutes string `env:"CHANNEL_ROUTES" envDefault:"chat=overdo-chat"`
	// DefaultChannel is used for users without a channel and for unknown channels.
	DefaultChannel string `env:"DEFAULT_CHANNEL" envDefault:"chat"`
	// QueueConversationInboundURI is the queue inbound messages arrive on.
	QueueConversationInboundURI string `env:"QUEUE_CONVERSATION_INBOUND_URI" envDefault:"mem://overdo.conversation.inbound"`
	// ConversationInboundLimit caps inbound messages per user per ConversationInboundWindow.
	ConversationInboundLimit  int           `env:"CONVERSATION_INBOUND_LIMIT"  envDefault:"20"`
	ConversationInboundWindow time.Duration `env:"CONVERSATION_INBOUND_WINDOW" envDefault:"10m"`
	// ConversationPartitions lists the "<tenant>/<partition>" pairs conversations
	// run in; read it through Partitions.
	ConversationPartitions []string `env:"CONVERSATION_PARTITIONS" envDefault:"9bsv0s0hijjg02z5lbjg/9bsv0s0hijjg02qk7l1g" envSeparator:","`

	// TrustageServiceURI is the address of Trustage, which keeps the time of check-ins.
	TrustageServiceURI string `env:"TRUSTAGE_SERVICE_URI"`
	// TrustageHTTPTimeout is the client-level timeout of every Trustage call.
	TrustageHTTPTimeout time.Duration `env:"TRUSTAGE_HTTP_TIMEOUT" envDefault:"10s"`
	// TrustageCallbackEndpoint is where Trustage reaches this service; read it
	// through CallbackEndpoint.
	TrustageCallbackEndpoint string `env:"TRUSTAGE_CALLBACK_ENDPOINT"`
	// QueueCheckinIngestURI is the queue that hands planned check-ins to Trustage.
	// Overdo both publishes to it and consumes it.
	QueueCheckinIngestURI string `env:"QUEUE_CHECKIN_INGEST_URI" envDefault:"mem://overdo.checkins.ingest"`
	// QueueJobsURI is the queue of Overdo's own work, such as check-ins to fire.
	// Overdo both publishes to it and consumes it.
	QueueJobsURI string `env:"QUEUE_JOBS_URI" envDefault:"mem://overdo.jobs"`
	// JobCallers lists the service names that may call the job routes; read it
	// through JobCallerNames.
	JobCallers []string `env:"JOB_CALLERS" envDefault:"service_trustage" envSeparator:","`

	// CalendarHTTPTimeout bounds every call to Google/Microsoft.
	CalendarHTTPTimeout time.Duration `env:"CALENDAR_HTTP_TIMEOUT" envDefault:"15s"`
	// GoogleCalendarQPS and MicrosoftCalendarQPS cap the requests a second to each
	// provider, from all replicas together. Google allows a project 10,000 a
	// minute and counts in sliding windows.
	GoogleCalendarQPS    float64 `env:"GOOGLE_CALENDAR_QPS"    envDefault:"10"`
	MicrosoftCalendarQPS float64 `env:"MICROSOFT_CALENDAR_QPS" envDefault:"10"`
	// MaxReplicas is the most replicas that ever run at once: the autoscaler's
	// maximum plus the surge of a rolling update plus those still shutting down. Each
	// takes that share of a quota, so a number that is too low breaks the provider's
	// limits.
	MaxReplicas int `env:"MAX_REPLICAS" envDefault:"5"`
	// CalendarPublicURL is where browsers reach the pages that connect a calendar from
	// a conversation, like https://api.example.org/overdo/calendar. Empty turns that off. The
	// providers have to know this address followed by /callback as a redirect URI.
	CalendarPublicURL string `env:"CALENDAR_PUBLIC_URL"`
	// QueueCalendarOpsURI is the queue of bookings to make and to remove. Overdo both
	// publishes to it and consumes it.
	QueueCalendarOpsURI string `env:"QUEUE_CALENDAR_OPS_URI" envDefault:"mem://overdo.calendar.ops"`
	// CalendarUserMinInterval keeps the calls for one person's calendar apart.
	CalendarUserMinInterval time.Duration `env:"CALENDAR_USER_MIN_INTERVAL" envDefault:"1s"`

	// HTTPRequestTimeout bounds every inbound API request.
	HTTPRequestTimeout time.Duration `env:"HTTP_REQUEST_TIMEOUT" envDefault:"90s"`

	// Review defaults.
	DefaultReviewFrequency    string `env:"DEFAULT_REVIEW_FREQUENCY"     envDefault:"weekly"`
	DefaultReviewSessionCount int    `env:"DEFAULT_REVIEW_SESSION_COUNT" envDefault:"5"`

	// SchedulerSearchWindowDays is how many days ahead to look for a free working slot.
	SchedulerSearchWindowDays int `env:"SCHEDULER_SEARCH_WINDOW_DAYS" envDefault:"7"`
}

const (
	defaultDailyLLMCalls              = 60
	defaultDailyLLMCallsConversations = 30
)

// DailyLLMCalls is the per-user daily LLM quota (0 disables). An explicit
// LLM_DAILY_CALLS_PER_USER always wins; unset it is 30 when conversations
// are enabled and 60 otherwise.
func (c *Config) DailyLLMCalls() int {
	switch {
	case c.LLMDailyCallsPerUser != nil:
		return *c.LLMDailyCallsPerUser
	case c.ConversationsEnabled:
		return defaultDailyLLMCallsConversations
	default:
		return defaultDailyLLMCalls
	}
}

// FastModel returns the model for low-stakes generations.
func (c *Config) FastModel() string {
	if c.LLMFastModel != "" {
		return c.LLMFastModel
	}
	return c.LLMModel
}

// EncryptionKey decodes and validates TokenEncryptionKey.
func (c *Config) EncryptionKey() ([]byte, error) {
	key, err := hex.DecodeString(strings.TrimSpace(c.TokenEncryptionKey))
	if err != nil {
		return nil, fmt.Errorf("TOKEN_ENCRYPTION_KEY must be hex: %w", err)
	}
	if len(key) != tokenEncryptionKeyBytes {
		return nil, fmt.Errorf(
			"TOKEN_ENCRYPTION_KEY must decode to %d bytes, got %d",
			tokenEncryptionKeyBytes,
			len(key),
		)
	}
	if isAllZero(key) {
		return nil, errors.New("TOKEN_ENCRYPTION_KEY must not be all zeros")
	}
	return key, nil
}

// StateSecret decodes and validates OAuthStateSecret.
func (c *Config) StateSecret() ([]byte, error) {
	secret, err := hex.DecodeString(strings.TrimSpace(c.OAuthStateSecret))
	if err != nil {
		return nil, fmt.Errorf("OAUTH_STATE_SECRET must be hex: %w", err)
	}
	if len(secret) < minStateSecretBytes {
		return nil, fmt.Errorf("OAUTH_STATE_SECRET must decode to at least %d bytes", minStateSecretBytes)
	}
	if isAllZero(secret) {
		return nil, errors.New("OAUTH_STATE_SECRET must not be all zeros")
	}
	return secret, nil
}

// ChannelRouteMap parses ChannelRoutes into channel -> route.
func (c *Config) ChannelRouteMap() (map[string]string, error) {
	routes := make(map[string]string)
	for _, pair := range strings.Split(c.ChannelRoutes, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		channel, route, ok := strings.Cut(pair, "=")
		channel, route = strings.TrimSpace(channel), strings.TrimSpace(route)
		if !ok || channel == "" || route == "" {
			return nil, fmt.Errorf("CHANNEL_ROUTES entry %q must be channel=route", pair)
		}
		routes[channel] = route
	}
	return routes, nil
}

// CalendarEnabled reports whether any calendar provider is configured.
func (c *Config) CalendarEnabled() bool {
	return c.GoogleClientID != "" || c.MicrosoftClientID != ""
}

// ValidateRuntime checks the configuration the serving process needs. It is
// strict so that a misconfigured deploy fails at start instead of at first use.
func (c *Config) ValidateRuntime() error {
	var errs []error

	if strings.TrimSpace(c.LLMAPIKey) == "" {
		errs = append(errs, errors.New("LLM_API_KEY is required"))
	}
	if strings.TrimSpace(c.LLMModel) == "" {
		errs = append(errs, errors.New("LLM_MODEL is required"))
	}
	if c.LLMRequestTimeout <= 0 {
		errs = append(errs, errors.New("LLM_REQUEST_TIMEOUT must be positive"))
	}
	if c.DailyLLMCalls() < 0 {
		errs = append(errs, errors.New("LLM_DAILY_CALLS_PER_USER must not be negative"))
	}
	if c.SchedulerSearchWindowDays <= 0 {
		errs = append(errs, errors.New("SCHEDULER_SEARCH_WINDOW_DAYS must be positive"))
	}

	if c.CalendarEnabled() {
		errs = append(errs, c.validateCalendar()...)
	}
	if c.ConversationsEnabled {
		errs = append(errs, c.validateConversations()...)
	}

	return errors.Join(errs...)
}

// ValidateSetup checks what setting up conversations needs: it registers
// templates and workflows with other services. Migrations need none of it.
func (c *Config) ValidateSetup() error {
	if !c.ConversationsEnabled {
		return nil
	}
	var errs []error
	for name, value := range map[string]string{
		"NOTIFICATION_SERVICE_URI": c.NotificationServiceURI,
		"TRUSTAGE_SERVICE_URI":     c.TrustageServiceURI,
		"TRUSTAGE_CALLBACK_ENDPOINT, or an address as OAUTH2_RESOURCE_AUDIENCE,": c.CallbackEndpoint(),
	} {
		if strings.TrimSpace(value) == "" {
			errs = append(errs, fmt.Errorf("%s is required to set up conversations", name))
		}
	}
	return errors.Join(append(errs, c.validatePartitions()...)...)
}

// Partitions returns the entries of CONVERSATION_PARTITIONS.
func (c *Config) Partitions() []string { return entries(c.ConversationPartitions) }

// JobCallerNames returns the entries of JOB_CALLERS.
func (c *Config) JobCallerNames() []string { return entries(c.JobCallers) }

// entries returns a list as it was meant: without spaces and empty entries.
func entries(list []string) []string {
	var out []string
	for _, entry := range list {
		if entry = strings.TrimSpace(entry); entry != "" {
			out = append(out, entry)
		}
	}
	return out
}

func (c *Config) validatePartitions() []error {
	partitions := c.Partitions()
	if len(partitions) == 0 {
		return []error{errors.New("CONVERSATION_PARTITIONS is required when conversations are enabled")}
	}
	var errs []error
	for _, p := range partitions {
		tenant, partition, ok := strings.Cut(p, "/")
		if !ok || tenant == "" || partition == "" {
			errs = append(errs, fmt.Errorf("CONVERSATION_PARTITIONS entry %q must be tenant/partition", p))
		}
	}
	return errs
}

// CallbackEndpoint is the address Trustage calls this service at: the configured
// one, or else this service's own audience when that is an address, as it is on
// the platform gateway. It is empty when neither is.
func (c *Config) CallbackEndpoint() string {
	for _, address := range []string{c.TrustageCallbackEndpoint, c.GetResourceAudience()} {
		address = strings.TrimRight(strings.TrimSpace(address), "/")
		if strings.HasPrefix(address, "https://") || strings.HasPrefix(address, "http://") {
			return address
		}
	}
	return ""
}

func (c *Config) validateConversations() []error {
	var errs []error
	if strings.TrimSpace(c.NotificationServiceURI) == "" {
		errs = append(errs, errors.New("NOTIFICATION_SERVICE_URI is required when conversations are enabled"))
	}
	if c.NotificationHTTPTimeout <= 0 {
		errs = append(errs, errors.New("NOTIFICATION_HTTP_TIMEOUT must be positive"))
	}
	if c.NotificationHTTPTimeout > maxNotificationTimeout {
		errs = append(errs, fmt.Errorf("NOTIFICATION_HTTP_TIMEOUT must be at most %s when conversations are enabled",
			maxNotificationTimeout))
	}
	routes, err := c.ChannelRouteMap()
	switch {
	case err != nil:
		errs = append(errs, err)
	case routes[c.DefaultChannel] == "":
		errs = append(errs, fmt.Errorf("CHANNEL_ROUTES has no route for DEFAULT_CHANNEL %q", c.DefaultChannel))
	}
	if c.ConversationInboundLimit <= 0 || c.ConversationInboundWindow <= 0 {
		errs = append(errs, errors.New("CONVERSATION_INBOUND_LIMIT and CONVERSATION_INBOUND_WINDOW must be positive"))
	}
	errs = append(errs, c.validatePartitions()...)
	if len(c.JobCallerNames()) == 0 {
		errs = append(errs, errors.New("JOB_CALLERS is required when conversations are enabled"))
	}
	for _, q := range []struct {
		name, uri  string
		minBackoff time.Duration
	}{
		{"QUEUE_CONVERSATION_INBOUND_URI", c.QueueConversationInboundURI, minQueueBackoff},
		{"QUEUE_CHECKIN_INGEST_URI", c.QueueCheckinIngestURI, minQueueBackoff},
		{"QUEUE_JOBS_URI", c.QueueJobsURI, minJobBackoff},
	} {
		errs = append(errs, c.validateQueue(q.name, q.uri, q.minBackoff)...)
	}
	if strings.TrimSpace(c.TrustageServiceURI) == "" {
		errs = append(errs, errors.New("TRUSTAGE_SERVICE_URI is required when conversations are enabled"))
	}
	if c.TrustageHTTPTimeout <= 0 {
		errs = append(errs, errors.New("TRUSTAGE_HTTP_TIMEOUT must be positive"))
	}
	if c.LLMMaxRetries < 0 ||
		c.LLMRequestTimeout > (ConversationTurnLease-turnLeaseMargin)/time.Duration(c.LLMMaxRetries+1) {
		errs = append(errs, fmt.Errorf(
			"LLM_REQUEST_TIMEOUT x (LLM_MAX_RETRIES + 1) must not exceed %s when conversations are enabled",
			ConversationTurnLease-turnLeaseMargin))
	}
	return errs
}

// ConversationTurnLease is how long a delivery may work on a message without
// renewing its lease, which it does before each model call. One call, with its
// retries, therefore has to fit in it; a wait the endpoint asks for counts
// towards the timeout of the try before it.
const ConversationTurnLease = 3 * time.Minute

// turnLeaseMargin is what the work around a model call may take.
const turnLeaseMargin = 15 * time.Second

// minQueueBackoff is how long a queue has to wait before it
// delivers a message again. It is also the consumer's ack_wait, so it must be
// longer than ConversationTurnLease. A booking, which keeps trying for 20 seconds,
// is over by then too.
const minQueueBackoff = 5 * time.Minute

const (
	// JobRetryFor is how long one delivery of a job goes on trying after its
	// first try failed.
	JobRetryFor = 20 * time.Second
	// minJobBackoff is minQueueBackoff for the queue of jobs, which make no model
	// calls.
	minJobBackoff = time.Minute
	// jobMargin is what the rest of two tries may take.
	jobMargin = 10 * time.Second
	// maxNotificationTimeout has a delivery end before minJobBackoff, also when
	// the notification service times out: a try makes one call to it, and the last
	// try starts JobRetryFor after the first at the latest.
	maxNotificationTimeout = (minJobBackoff - JobRetryFor - jobMargin) / 2
)

// validateQueue checks the queue that the variable name configures as uri. Its
// deliveries have to be at least minBackoff apart.
func (c *Config) validateQueue(name, uri string, minBackoff time.Duration) []error {
	switch uri = strings.TrimSpace(uri); {
	case uri == "":
		return []error{errors.New(name + " is required")}
	case strings.HasPrefix(uri, "mem://") && c.inDeployedEnvironment():
		return []error{errors.New(name + " must not be mem:// in staging or production")}
	case strings.HasPrefix(uri, "nats://") && c.inDeployedEnvironment():
		return validateNATS(name, uri, minBackoff)
	}
	return nil
}

// validateNATS checks that the consumer uri describes loses no message:
// it outlives a restart, waits between deliveries, and never gives up. NATS
// defaults to none of the first two. It also checks that messages come one by one:
// the driver holds a batch back until it is full or minutes are over. Errors leave
// out the URI, which may hold a password.
func validateNATS(name, uri string, minBackoff time.Duration) []error {
	u, err := url.Parse(uri)
	if err != nil {
		return []error{errors.New(name + " is not a valid URI")}
	}
	var errs []error
	q := u.Query()
	if on, parseErr := strconv.ParseBool(q.Get("jetstream")); parseErr != nil || !on {
		errs = append(errs, errors.New(name+" needs jetstream=true in staging or production"))
	}
	if q.Get("consumer_durable_name") == "" {
		errs = append(errs, errors.New(name+" needs a consumer_durable_name in staging or production"))
	}
	if ack := q.Get("consumer_ack_policy"); ack != "" && ack != "explicit" {
		errs = append(
			errs,
			errors.New(name+" needs consumer_ack_policy=explicit, so that each message is acknowledged"),
		)
	}
	for _, wait := range strings.Split(q.Get("consumer_backoff"), ",") {
		if d, parseErr := time.ParseDuration(wait); parseErr != nil || d < minBackoff {
			errs = append(errs, fmt.Errorf(
				"%s needs a consumer_backoff of at least %s at every step, such as 5m or 5m,15m,1h", name, minBackoff))
			break
		}
	}
	if q.Get("consumer_max_deliver") != "-1" {
		errs = append(errs, errors.New(name+" needs consumer_max_deliver=-1, so that no message is given up"))
	}
	for _, limit := range []string{"receive_batch_max_batch_size", "receive_batch_max_handlers"} {
		if q.Get(limit) != "1" {
			errs = append(errs, errors.New(name+" needs "+limit+"=1, so that no message is held back for minutes"))
		}
	}
	return errs
}

func (c *Config) inDeployedEnvironment() bool {
	switch strings.ToLower(strings.TrimSpace(c.Environment())) {
	case "staging", "production", "prod":
		return true
	default:
		return false
	}
}

const (
	// minCalendarUserInterval is ten times less often than Google allows per person.
	minCalendarUserInterval = time.Second
	// maxCalendarHTTPTimeout lets a calendar operation end before its queue
	// delivers it again.
	maxCalendarHTTPTimeout = 15 * time.Second
)

func (c *Config) validateCalendar() []error {
	var errs []error
	if _, err := c.EncryptionKey(); err != nil {
		errs = append(errs, err)
	}
	if _, err := c.StateSecret(); err != nil {
		errs = append(errs, err)
	}
	if c.OAuthStateTTL <= 0 {
		errs = append(errs, errors.New("OAUTH_STATE_TTL must be positive"))
	}
	for name, qps := range map[string]float64{
		"GOOGLE_CALENDAR_QPS": c.GoogleCalendarQPS, "MICROSOFT_CALENDAR_QPS": c.MicrosoftCalendarQPS,
	} {
		if !(qps > 0) || math.IsInf(qps, 1) { // NaN is refused too
			errs = append(errs, errors.New(name+" must be positive"))
		}
	}
	if err := c.validateCalendarPages(); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, c.validateQueue("QUEUE_CALENDAR_OPS_URI", c.QueueCalendarOpsURI, minQueueBackoff)...)
	if c.MaxReplicas < 1 {
		errs = append(errs, errors.New("MAX_REPLICAS must be at least 1"))
	}
	if c.CalendarUserMinInterval < minCalendarUserInterval {
		errs = append(errs, fmt.Errorf("CALENDAR_USER_MIN_INTERVAL must be at least %s", minCalendarUserInterval))
	}
	if c.CalendarHTTPTimeout <= 0 || c.CalendarHTTPTimeout > maxCalendarHTTPTimeout {
		errs = append(errs, fmt.Errorf("CALENDAR_HTTP_TIMEOUT must be positive and at most %s", maxCalendarHTTPTimeout))
	}
	if c.GoogleClientID != "" && (c.GoogleClientSecret == "" || c.GoogleRedirectURI == "") {
		errs = append(
			errs,
			errors.New("GOOGLE_CLIENT_SECRET and GOOGLE_REDIRECT_URI are required with GOOGLE_CLIENT_ID"),
		)
	}
	if c.MicrosoftClientID != "" && (c.MicrosoftClientSecret == "" || c.MicrosoftRedirectURI == "") {
		errs = append(errs,
			errors.New("MICROSOFT_CLIENT_SECRET and MICROSOFT_REDIRECT_URI are required with MICROSOFT_CLIENT_ID"))
	}
	return errs
}

// validateCalendarPages checks the address of the pages that links lead to.
func (c *Config) validateCalendarPages() error {
	if c.CalendarPublicURL == "" {
		return nil
	}
	public, err := url.Parse(c.CalendarPublicURL)
	if err != nil || public.Scheme != "https" || public.Host == "" || public.RawQuery != "" ||
		!strings.HasSuffix(public.Path, "/calendar") {
		return errors.New("CALENDAR_PUBLIC_URL must be an https address that ends in /calendar")
	}
	return nil
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}
