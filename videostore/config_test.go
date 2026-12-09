package videostore

import (
	"testing"

	"go.viam.com/test"
)

func TestStorageMinFreeGB(t *testing.T) {
	t.Run("unset uses the default", func(t *testing.T) {
		got := applyStorageDefaults(Storage{SizeGB: 10}, "vs")
		test.That(t, got.MinFreeGB, test.ShouldEqual, defaultMinFreeGB)
	})

	t.Run("zero turns it off", func(t *testing.T) {
		zero := 0
		got := applyStorageDefaults(Storage{SizeGB: 10, MinFreeGB: &zero}, "vs")
		test.That(t, got.MinFreeGB, test.ShouldEqual, 0)
	})

	t.Run("a set value is kept", func(t *testing.T) {
		twenty := 20
		got := applyStorageDefaults(Storage{SizeGB: 10, MinFreeGB: &twenty}, "vs")
		test.That(t, got.MinFreeGB, test.ShouldEqual, 20)
	})

	t.Run("a negative value fails validation", func(t *testing.T) {
		negative := -1
		cfg := &Config{Storage: Storage{SizeGB: 10, MinFreeGB: &negative}}
		_, _, err := cfg.Validate("path")
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "min_free_gb")
	})
}
