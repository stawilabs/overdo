package calendar

// OAuth form field names and common API JSON keys shared by providers.
const (
	formKeyClientID     = "client_id"
	formKeyRedirectURI  = "redirect_uri"
	formKeyCode         = "code"
	formKeyScope        = "scope"
	formKeyClientSecret = "client_secret"
	formKeyGrantType    = "grant_type"
	formKeyRefreshToken = "refresh_token"
	formKeyResponseType = "response_type"

	jsonKeyDateTime = "dateTime"
	jsonKeyStart    = "start"
	jsonKeyEnd      = "end"
	jsonKeyTimeZone = "timeZone"

	timeZoneUTC = "UTC"

	grantTypeAuthCode     = "authorization_code"
	grantTypeRefreshToken = "refresh_token"
	responseTypeCode      = "code"

	headerAuthorization = "Authorization"
	headerContentType   = "Content-Type"
	contentTypeJSON     = "application/json"
	contentTypeForm     = "application/x-www-form-urlencoded"
	bearerPrefix        = "Bearer "
)
