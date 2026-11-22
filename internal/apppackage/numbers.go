package apppackage

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

var yamlDecimal = regexp.MustCompile(`^([+-]?)([0-9]*)(?:\.([0-9]*))?(?:[eE]([+-]?[0-9]+))?$`)

func exactYAMLNumber(node *yaml.Node, decoded float64) (any, error) {
	if math.IsInf(decoded, 0) || math.IsNaN(decoded) {
		return nil, fmt.Errorf("YAML numbers must be finite")
	}
	if node.Style&yaml.TaggedStyle != 0 {
		// An explicit float tag can coerce a YAML integer, including
		// nondecimal radices. Recover the value before that coercion.
		integerNode := *node
		integerNode.Tag = "!!int"
		var exact any
		if err := integerNode.Decode(&exact); err == nil {
			return exact, nil
		}
	}
	lexeme := strings.ReplaceAll(node.Value, "_", "")
	parts := yamlDecimal.FindStringSubmatch(lexeme)
	if parts == nil {
		return decoded, nil
	}
	if strings.Trim(parts[2]+parts[3], "0") == "" {
		return 0, nil
	}
	whole := strings.TrimLeft(parts[2], "0")
	if whole == "" {
		whole = "0"
	}
	if parts[1] == "-" {
		whole = "-" + whole
	}
	if frac := strings.TrimRight(parts[3], "0"); frac != "" {
		whole += "." + frac
	}
	exponent := 0
	if parts[4] != "" {
		var err error
		exponent, err = strconv.Atoi(parts[4])
		if err != nil {
			return nil, fmt.Errorf("YAML number has an out-of-range exponent")
		}
		whole += "e" + strconv.Itoa(exponent)
	}
	number := json.Number(whole)
	if n, ok := exactJSONInteger(number); ok {
		// The typed decoder accepts integral JSON without a decimal point.
		return n, nil
	}
	// JSON Schema builds exact rationals from these numbers. Bound the
	// digits and exponent so that conversion stays small.
	if len(number) > 1024 || exponent < -1024 || exponent > 1024 {
		return nil, fmt.Errorf("YAML number exceeds supported precision")
	}
	if decoded == 0 {
		return nil, fmt.Errorf("YAML number is smaller than the supported range")
	}
	return number, nil
}
