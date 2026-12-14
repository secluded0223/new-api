package common

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

const (
	RequestBodyAuditMaxSourceBytes = 8 << 20
	RequestBodyAuditMaxStoredBytes = 16 << 10
	requestBodyAuditMaxStringBytes = 2 << 10
)

var requestBodyAuditSensitiveKeys = map[string]struct{}{
	"access_token":  {},
	"api_key":       {},
	"apikey":        {},
	"authorization": {},
	"client_secret": {},
	"password":      {},
	"private_key":   {},
	"secret":        {},
	"token":         {},
}

var requestBodyAuditBinaryKeys = map[string]struct{}{
	"audio":    {},
	"b64_json": {},
	"data":     {},
	"file":     {},
	"image":    {},
}

var requestBodyAuditOmittedKeys = map[string]struct{}{
	"client_metadata":   {},
	"encrypted_content": {},
	"include":           {},
	"instructions":      {},
}

var requestBodyAuditUserRequestMarkers = []string{
	"## My request for Codex:",
	"## My request:",
}

// RequestBodyAuditFields returns the sanitized request-body audit fields. They
// carry raw prompts, so callers must store them in a root-only scope.
func RequestBodyAuditFields(c *gin.Context) map[string]interface{} {
	if !RequestBodyLogEnabled || c == nil {
		return nil
	}
	fields := make(map[string]interface{})
	attachRequestBodyAuditFields(c, fields)
	if len(fields) == 0 {
		return nil
	}
	return fields
}

// AttachRequestBodyAudit writes the audit fields into a legacy map, keeping the
// historical other.admin_info layout.
func AttachRequestBodyAudit(c *gin.Context, other map[string]interface{}) {
	if !RequestBodyLogEnabled || c == nil || other == nil {
		return
	}
	attachRequestBodyAuditFields(c, requestBodyAuditAdminInfo(other))
}

func attachRequestBodyAuditFields(c *gin.Context, adminInfo map[string]interface{}) {
	requestBody, bodySize, found := cachedRequestBody(c)
	if !found || bodySize == 0 {
		return
	}

	if bodySize > RequestBodyAuditMaxSourceBytes {
		adminInfo["request_body_omitted_reason"] = "too_large"
		return
	}

	trimmedBody := bytes.TrimSpace(requestBody)
	if len(trimmedBody) == 0 || (trimmedBody[0] != '{' && trimmedBody[0] != '[') {
		return
	}

	var payload interface{}
	if err := Unmarshal(trimmedBody, &payload); err != nil {
		adminInfo["request_body_omitted_reason"] = "invalid_json"
		return
	}

	truncated := false
	compactPayload := compactRequestBodyAuditPayload(payload, &truncated)
	sanitizedBody, err := Marshal(sanitizeRequestBodyAuditValue(compactPayload, "", &truncated))
	if err != nil {
		return
	}

	if len(sanitizedBody) > RequestBodyAuditMaxStoredBytes {
		adminInfo["request_body"] = truncateUTF8Bytes(string(sanitizedBody), RequestBodyAuditMaxStoredBytes)
		adminInfo["request_body_truncated"] = true
		return
	}
	adminInfo["request_body"] = string(sanitizedBody)
	if truncated {
		adminInfo["request_body_truncated"] = true
	}
}

func compactRequestBodyAuditPayload(payload interface{}, truncated *bool) interface{} {
	request, ok := payload.(map[string]interface{})
	if !ok {
		return payload
	}

	for _, key := range []string{"messages", "input"} {
		if values, ok := request[key].([]interface{}); ok && len(values) > 0 {
			message, ok := requestBodyAuditCurrentMessage(values).(map[string]interface{})
			if !ok {
				continue
			}
			for _, contentKey := range []string{"content", "text", "prompt"} {
				if content, exists := message[contentKey]; exists {
					return map[string]interface{}{
						"content": compactRequestBodyAuditUserContent(content, truncated),
					}
				}
			}
		}
	}

	for _, key := range []string{"input", "prompt"} {
		if content, exists := request[key]; exists {
			return map[string]interface{}{
				"content": compactRequestBodyAuditUserContent(content, truncated),
			}
		}
	}
	return payload
}

func cachedRequestBody(c *gin.Context) ([]byte, int64, bool) {
	if storageValue, exists := c.Get(KeyBodyStorage); exists {
		if storage, ok := storageValue.(BodyStorage); ok && storage != nil {
			bodySize := storage.Size()
			if bodySize > RequestBodyAuditMaxSourceBytes {
				return nil, bodySize, true
			}
			requestBody, err := storage.Bytes()
			return requestBody, bodySize, err == nil
		}
	}

	if bodyValue, exists := c.Get(KeyRequestBody); exists {
		if requestBody, ok := bodyValue.([]byte); ok {
			return requestBody, int64(len(requestBody)), true
		}
	}
	return nil, 0, false
}

func requestBodyAuditAdminInfo(other map[string]interface{}) map[string]interface{} {
	if adminInfo, ok := other["admin_info"].(map[string]interface{}); ok {
		return adminInfo
	}
	adminInfo := make(map[string]interface{})
	other["admin_info"] = adminInfo
	return adminInfo
}

func sanitizeRequestBodyAuditValue(value interface{}, key string, truncated *bool) interface{} {
	switch typedValue := value.(type) {
	case map[string]interface{}:
		for key, child := range typedValue {
			normalizedKey := strings.ReplaceAll(strings.ToLower(key), "-", "_")
			if _, omitted := requestBodyAuditOmittedKeys[normalizedKey]; omitted {
				delete(typedValue, key)
				*truncated = true
				continue
			}
			_, sensitive := requestBodyAuditSensitiveKeys[normalizedKey]
			if sensitive || strings.HasSuffix(normalizedKey, "_token") ||
				strings.HasSuffix(normalizedKey, "_secret") ||
				strings.HasSuffix(normalizedKey, "_password") ||
				strings.HasSuffix(normalizedKey, "_api_key") {
				typedValue[key] = "[redacted]"
				continue
			}
			if stringValue, ok := child.(string); ok && len(stringValue) > 1024 {
				if _, binary := requestBodyAuditBinaryKeys[normalizedKey]; binary {
					typedValue[key] = "[binary data omitted]"
					continue
				}
			}
			typedValue[key] = sanitizeRequestBodyAuditValue(child, normalizedKey, truncated)
		}
	case []interface{}:
		if key == "messages" || key == "input" {
			return sanitizeRequestBodyAuditList(typedValue, truncated)
		}
		for index, child := range typedValue {
			typedValue[index] = sanitizeRequestBodyAuditValue(child, key, truncated)
		}
	case string:
		lowerValue := strings.ToLower(typedValue)
		if strings.HasPrefix(lowerValue, "data:") && strings.Contains(lowerValue, ";base64,") {
			return "[binary data omitted]"
		}
		if len(typedValue) > requestBodyAuditMaxStringBytes {
			*truncated = true
			return truncateUTF8Bytes(typedValue, requestBodyAuditMaxStringBytes) + "...[truncated]"
		}
	}
	return value
}

func sanitizeRequestBodyAuditList(values []interface{}, truncated *bool) []interface{} {
	if len(values) == 0 {
		return values
	}

	if len(values) > 1 {
		*truncated = true
	}
	return []interface{}{sanitizeRequestBodyAuditMessage(requestBodyAuditCurrentMessage(values), truncated)}
}

func sanitizeRequestBodyAuditMessage(value interface{}, truncated *bool) interface{} {
	message, ok := value.(map[string]interface{})
	if !ok {
		return sanitizeRequestBodyAuditValue(value, "", truncated)
	}

	compact := make(map[string]interface{})
	for _, key := range []string{"role", "type", "name", "content", "text", "prompt"} {
		if child, exists := message[key]; exists {
			if key == "content" || key == "text" || key == "prompt" {
				child = compactRequestBodyAuditUserContent(child, truncated)
			}
			compact[key] = sanitizeRequestBodyAuditValue(child, key, truncated)
		}
	}
	if len(compact) == 0 {
		return sanitizeRequestBodyAuditValue(value, "", truncated)
	}
	return compact
}

func compactRequestBodyAuditUserContent(value interface{}, truncated *bool) interface{} {
	sanitizedValue := sanitizeRequestBodyAuditUserContent(value, truncated)
	parts, ok := sanitizedValue.([]interface{})
	if !ok {
		return sanitizedValue
	}

	textParts := make([]string, 0, len(parts))
	for _, part := range parts {
		switch typedPart := part.(type) {
		case string:
			if typedPart != "" {
				textParts = append(textParts, typedPart)
			}
		case map[string]interface{}:
			for _, key := range []string{"text", "content", "prompt"} {
				if text, ok := typedPart[key].(string); ok && text != "" {
					textParts = append(textParts, text)
					break
				}
			}
		}
	}
	if len(textParts) == 0 {
		return sanitizedValue
	}
	return strings.Join(textParts, "\n")
}

func sanitizeRequestBodyAuditUserContent(value interface{}, truncated *bool) interface{} {
	switch typedValue := value.(type) {
	case string:
		sanitizedValue := typedValue
		markerIndex := -1
		markerLength := 0
		for _, marker := range requestBodyAuditUserRequestMarkers {
			if index := strings.LastIndex(sanitizedValue, marker); index > markerIndex {
				markerIndex = index
				markerLength = len(marker)
			}
		}
		if markerIndex >= 0 {
			sanitizedValue = sanitizedValue[markerIndex+markerLength:]
		} else {
			const contextStart = "<in-app-browser-context"
			const contextEnd = "</in-app-browser-context>"
			for {
				startIndex := strings.Index(sanitizedValue, contextStart)
				if startIndex < 0 {
					break
				}
				endOffset := strings.Index(sanitizedValue[startIndex:], contextEnd)
				if endOffset < 0 {
					sanitizedValue = sanitizedValue[:startIndex]
					break
				}
				endIndex := startIndex + endOffset + len(contextEnd)
				sanitizedValue = sanitizedValue[:startIndex] + sanitizedValue[endIndex:]
			}
		}
		sanitizedValue = strings.TrimSpace(sanitizedValue)
		return sanitizedValue
	case []interface{}:
		for index, child := range typedValue {
			typedValue[index] = sanitizeRequestBodyAuditUserContent(child, truncated)
		}
	case map[string]interface{}:
		for key, child := range typedValue {
			typedValue[key] = sanitizeRequestBodyAuditUserContent(child, truncated)
		}
	}
	return value
}

func requestBodyAuditCurrentMessage(values []interface{}) interface{} {
	selectedIndex := len(values) - 1
	for index := len(values) - 1; index >= 0; index-- {
		if requestBodyAuditMessageRole(values[index]) == "user" {
			selectedIndex = index
			break
		}
	}
	return values[selectedIndex]
}

func requestBodyAuditMessageRole(value interface{}) string {
	message, ok := value.(map[string]interface{})
	if !ok {
		return ""
	}
	role, ok := message["role"].(string)
	if !ok {
		return ""
	}
	return strings.ToLower(role)
}

func truncateUTF8Bytes(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	for limit > 0 && !utf8.ValidString(value[:limit]) {
		limit--
	}
	return value[:limit]
}
