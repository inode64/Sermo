package servicemgr

import (
	"context"
	"os"
	"testing"
)

func TestPropertyReadsDiscardPartialAnswers(t *testing.T) {
	keys := []string{systemctlPropertyMainPID, systemctlPropertyCGroup}
	for _, err := range []error{os.ErrPermission, context.DeadlineExceeded, os.ErrNotExist} {
		values, ok := readProperties(keys, func(iface, key string) (any, error) {
			if iface != serviceInterface {
				t.Fatal(iface)
			}
			if key == systemctlPropertyMainPID {
				return uint32(42), nil
			}
			return nil, err
		})
		if ok || values != nil {
			t.Fatalf("used a partial reply on %v", err)
		}
	}
	if _, ok := readProperties(keys, func(string, string) (any, error) { return "42", nil }); ok {
		t.Fatal("accepted a string as MainPID")
	}
	if _, ok := busProperties(t.Context(), t.TempDir()+"/missing", "test.service", keys...); ok {
		t.Fatal("missing bus answered")
	}
}

func TestUnitPropertiesAreFresh(t *testing.T) {
	for _, state := range []string{"activating", "active", "inactive"} {
		props, ok := readProperties([]string{systemctlPropertyActiveState, systemctlPropertyLoadState}, func(iface, key string) (any, error) {
			if iface != unitInterface {
				t.Fatal(iface)
			}
			if key == systemctlPropertyActiveState {
				return state, nil
			}
			return "loaded", nil
		})
		if !ok || props[systemctlPropertyActiveState] != state || props[systemctlPropertyLoadState] != "loaded" {
			t.Fatal(props)
		}
	}
}
