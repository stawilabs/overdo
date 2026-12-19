package conversation

import _ "stawi.org/overdo/pkg/metrictest" // sets the provider that tests read

// The instruments belong to the provider that is set when they are first used, and
// services that tests start set others.
func init() { metrics() }
