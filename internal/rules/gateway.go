package rules

import (
	"errors"
	"fmt"
)

func ValidateGatewayPolicy(mode, key, dedupKey string, dedupSeconds int, ordered bool, priority, window, size int, mappedKey bool) error {
	switch mode {
	case "single":
		if window != 0 || size != 0 {
			return errors.New("single mode does not use a window or batch size")
		}
	case "batch":
		if window < 1 || window > 300 || size < 2 || size > 100 {
			return errors.New("batch mode requires a window of 1–300 seconds and a size of 2–100")
		}
	case "count":
		if window < 1 || window > 300 || size != 0 {
			return errors.New("count mode requires a window of 1–300 seconds")
		}
	default:
		return errors.New("choose single, batch or count mode")
	}
	if mappedKey && (key != "" || mode == "single" && !ordered) {
		return errors.New("a grouping mapping replaces the key expression for grouping or ordering")
	}
	if (ordered || mode == "count") && key == "" && !mappedKey {
		return errors.New("ordering and count mode require a key expression or grouping mapping")
	}
	if (dedupSeconds > 0) != (dedupKey != "") || dedupSeconds < 0 || dedupSeconds > 3600 {
		return errors.New("deduplication requires both a key and a window of 1–3600 seconds")
	}
	if priority < 0 || priority > 9 {
		return errors.New("priority must be between 0 and 9")
	}
	for _, expression := range []string{key, dedupKey} {
		if expression != "" {
			if _, err := CompileExpression(expression, false); err != nil {
				return fmt.Errorf("key expression: %w", err)
			}
		}
	}
	return nil
}
