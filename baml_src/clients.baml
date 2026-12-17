// Retry policies.
retry_policy DefaultRetry {
  max_retries 3
  strategy {
    type exponential_backoff
    delay_ms 1000
    max_delay_ms 60000
    multiplier 2.0
  }
}

retry_policy FastRetry {
  max_retries 2
  strategy {
    type constant_delay
    delay_ms 200
  }
}

// LLM clients.
client<llm> AnthropicSonnet {
  provider anthropic
  retry_policy DefaultRetry
  options {
    model "claude-sonnet-4-20250514"
    max_tokens 4096
    temperature 0.0
    api_key env.ANTHROPIC_API_KEY
  }
}

client<llm> AnthropicHaiku {
  provider anthropic
  retry_policy FastRetry
  options {
    model "claude-haiku-4-5-20251001"
    max_tokens 2048
    temperature 0.2
    api_key env.ANTHROPIC_API_KEY
  }
}

// Reasoning client for complex proposals.
client<llm> Primary {
  provider fallback
  retry_policy DefaultRetry
  options {
    strategy [AnthropicSonnet]
  }
}

// Fast client for encouragement.
client<llm> Fast {
  provider fallback
  retry_policy FastRetry
  options {
    strategy [AnthropicHaiku]
  }
}
