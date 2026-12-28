package helper

import (
	"bytes"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

func ResolveIncomingBillingExprRequestInput(c *gin.Context, info *relaycommon.RelayInfo) (billingexpr.RequestInput, error) {
	return resolveBillingRequestInput(c, info, true, true)
}

// BillingRequestInputForExpr avoids loading disk-backed JSON or copying
// headers when the compiled pricing rule cannot read them.
func BillingRequestInputForExpr(c *gin.Context, info *relaycommon.RelayInfo, vars map[string]bool) (billingexpr.RequestInput, error) {
	return resolveBillingRequestInput(c, info, vars["param"], vars["header"])
}

func resolveBillingRequestInput(c *gin.Context, info *relaycommon.RelayInfo, body, headers bool) (billingexpr.RequestInput, error) {
	var input billingexpr.RequestInput
	if headers && info != nil {
		input.Headers = cloneStringMap(info.RequestHeaders)
	}
	if info != nil && info.BillingRequestInput != nil {
		src := info.BillingRequestInput
		if headers {
			for k, v := range src.Headers {
				input.Headers[k] = v
			}
		}
		if body && src.Body != nil {
			input.Body = bytes.Clone(src.Body)
		}
		input.ImageCount, input.Usage = src.ImageCount, src.Usage
	}

	if !body || input.Body != nil {
		return input, nil
	}

	bodyBytes, err := readIncomingBillingExprBody(c)
	if err != nil {
		return billingexpr.RequestInput{}, err
	}
	input.Body = bodyBytes
	return input, nil
}

func BuildBillingExprRequestInputFromRequest(request dto.Request, headers map[string]string) (billingexpr.RequestInput, error) {
	input := billingexpr.RequestInput{
		Headers: cloneStringMap(headers),
	}
	if request == nil {
		return input, nil
	}

	bodyBytes, err := common.Marshal(request)
	if err != nil {
		return billingexpr.RequestInput{}, err
	}
	input.Body = bodyBytes
	return input, nil
}

func readIncomingBillingExprBody(c *gin.Context) ([]byte, error) {
	if c == nil || c.Request == nil || !isJSONContentType(c.Request.Header.Get("Content-Type")) {
		return nil, nil
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return nil, err
	}
	return storage.Bytes()
}

func isJSONContentType(contentType string) bool {
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	return strings.HasPrefix(contentType, "application/json")
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return map[string]string{}
	}
	dst := make(map[string]string, len(src))
	for key, value := range src {
		if strings.TrimSpace(key) == "" {
			continue
		}
		dst[key] = value
	}
	return dst
}
