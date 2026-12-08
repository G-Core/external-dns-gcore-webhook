package gcoreprovider

// Conversion between external-dns flat record values and the Gcore DNS API
// "content" arrays. Ported from github.com/G-Core/gcore-dns-sdk-go v0.2.9
// (client_dto.go, Apache-2.0) so that records keep the exact wire format and
// delete matching of the previous SDK. Changes: the "svcb" type name is fixed,
// and an MX, SRV or CAA value with a bad number gives no content instead of 0.
// gcore-go has no equivalent helpers.

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// contentToString renders an API content array as a flat value.
// example from:
// tls-ech.dev.            899     IN      HTTPS   1 . ech=AEn+DQBFKwAgACABWIHUGj4u+PIggYXcR5JF0gYk3dCRioBW8uJq9H4mKAAIAAEAAQABAANAEnB1YmxpYy50bHMtZWNoLmRldgAA
// clickhouse.com.         899     IN      HTTPS   1 . alpn="h3,h3-29,h2" ipv4hint=172.66.40.249,172.66.43.7 ipv6hint=2606:4700:3108::ac42:28f9,2606:4700:3108::ac42:2b07
func contentToString(content []any) string {
	parts := make([]string, len(content))
	for i := range content {
		if arr, ok := content[i].([]any); ok {
			if len(arr) > 0 {
				key := fmt.Sprint(arr[0])
				if key == "alpn" { // only alpn quoted
					parts[i] = fmt.Sprintf(`%s="%s"`, key, valuesJoin(arr[1:]))
				} else if len(arr) == 1 {
					parts[i] = key
				} else {
					parts[i] = fmt.Sprintf(`%s=%s`, key, valuesJoin(arr[1:]))
				}
			}
		} else {
			parts[i] = fmt.Sprint(content[i])
		}
	}
	return strings.Join(parts, " ")
}

// valuesJoin joins https kv-params.
func valuesJoin(vs []any) (res string) {
	for _, v := range vs {
		res += "," + fmt.Sprint(v)
	}
	res = strings.Trim(res, ",")
	return res
}

type recordType interface {
	toContent() []any
}

// parseField parses a numeric field of a record value. bits is the size of
// the field: 16 for the MX and SRV numbers, 8 for the CAA flags. A value that
// is not a number or does not fit makes the whole record value invalid.
func parseField(s string, bits int) (int64, bool) {
	v, err := strconv.ParseUint(s, 10, bits)
	if err != nil {
		return 0, false
	}
	return int64(v), true
}

type recordTypeMX string

func (mx recordTypeMX) toContent() []any {
	parts := strings.Split(string(mx), " ")
	if len(parts) != 2 {
		return nil
	}
	priority, ok := parseField(parts[0], 16)
	if !ok {
		return nil
	}
	return []any{priority, parts[1]}
}

type recordTypeCAA string

func (caa recordTypeCAA) toContent() []any {
	parts := strings.Split(string(caa), " ")
	if len(parts) < 3 {
		return nil
	}
	flags, ok := parseField(parts[0], 8)
	if !ok {
		return nil
	}
	return []any{flags, parts[1], strings.Join(parts[2:], " ")}
}

type recordTypeHTTPSSVCB string

// tryParseUint16 returns x as uint16 when it fits, as float64 when it is a
// number that does not fit, and as the original string otherwise.
func tryParseUint16(x string) any {
	v, err := strconv.ParseFloat(x, 64)
	if err != nil {
		return x
	}
	if v > math.MaxUint16 || v < 0 {
		return v
	}
	u := uint16(v)
	if float64(u) != v { // contains fractional
		return v
	}
	return u
}

func (r recordTypeHTTPSSVCB) toContent() (res []any) {
	arr := strings.Split(string(r), ` `)
	if len(arr) == 0 {
		return []any{}
	}
	if len(arr) >= 1 { // try parse priority
		res = append(res, tryParseUint16(arr[0]))
	}
	if len(arr) >= 2 { // try parse port
		res = append(res, arr[1])
	}
	for i := 2; i < len(arr); i++ { // try parse params
		kvParam := arr[i]
		idx := strings.Index(kvParam, `=`) + 1
		if idx <= 0 {
			idx = len(kvParam) + 1
		}
		param := []any{}
		k := kvParam[:idx-1]
		param = append(param, k)
		if idx <= len(kvParam) {
			vStr := kvParam[idx:]
			vStr = strings.Trim(vStr, `"`) // remove quote
			vArr := strings.Split(vStr, `,`)
			for _, v := range vArr {
				if k == `port` { // try parse to number
					param = append(param, tryParseUint16(v))
					continue
				}
				param = append(param, v)
			}
		}
		res = append(res, param)
	}
	return res
}

type recordTypeSRV string

func (srv recordTypeSRV) toContent() []any {
	parts := strings.Split(string(srv), " ")
	if len(parts) != 4 {
		return nil
	}
	content := make([]any, len(parts))
	for i := range 3 {
		v, ok := parseField(parts[i], 16)
		if !ok {
			return nil
		}
		content[i] = v
	}
	content[3] = parts[3]

	return content
}

type recordTypeAny string

func (x recordTypeAny) toContent() []any {
	return []any{string(x)}
}

func toRecordType(rType, content string) recordType {
	switch strings.ToLower(rType) {
	case "mx":
		return recordTypeMX(content)
	case "caa":
		return recordTypeCAA(content)
	case "srv":
		return recordTypeSRV(content)
	case "https", "svcb":
		return recordTypeHTTPSSVCB(content)
	}
	return recordTypeAny(content)
}

// contentFromValue converts a flat external-dns value to an API content array.
func contentFromValue(rType, content string) []any {
	return toRecordType(rType, content).toContent()
}
