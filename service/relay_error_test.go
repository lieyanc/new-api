package service

import (
	"errors"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/stretchr/testify/assert"
)

func TestShouldDisableChannelIgnoresLocalErrors(t *testing.T) {
	previous := common.AutomaticDisableChannelEnabled
	common.AutomaticDisableChannelEnabled = true
	defer func() { common.AutomaticDisableChannelEnabled = previous }()
	err := errors.New("conversion failed")
	assert.False(t, ShouldDisableChannel(types.NewErrorWithStatusCode(err, types.ErrorCodeConvertRequestFailed, http.StatusUnauthorized)))
	assert.True(t, ShouldDisableChannel(types.NewError(err, types.ErrorCodeChannelInvalidKey)))
	upstream := types.NewOpenAIError(err, types.ErrorCodeBadResponseStatusCode, http.StatusForbidden)
	assert.Equal(t, "upstream", RelayErrorSource(types.NewErrorWithStatusCode(upstream, types.ErrorCodeInvalidRequest, http.StatusForbidden)))
}
