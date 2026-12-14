package openai

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestBillingUsageValid(t *testing.T) {
	for _, wire := range []string{
		`{}`, `{"input_tokens":0,"output_tokens":0}`, `{"prompt_tokens":12,"completion_tokens":5}`,
		`{"input_tokens_details":{"cache_write_tokens":7,"cache_write_tokens_details":{"ttl_30m_tokens":1,"ttl_12h_tokens":6}}}`,
		`{"output_tokens_details":{"reasoning_tokens":2,"image_tokens":4}}`,
	} {
		require.True(t, UsageValid(gjson.Parse(wire)), wire)
	}
	for _, wire := range []string{
		`null`, `[]`, `{"input_tokens":true}`, `{"input_tokens":{}}`, `{"input_tokens":-1}`, `{"input_tokens":"12"}`,
		`{"input_tokens":123.5}`, `{"output_tokens":9223372036854775808}`, `{"input_tokens":1,"\u0069nput_tokens":99}`,
		`{"output_tokens_details":{"image_tokens":false}}`, `{"input_tokens_details":{"cache_write_tokens_details":{"ttl_12h_tokens":"5"}}}`,
	} {
		require.False(t, UsageValid(gjson.Parse(wire)), wire)
	}
}
