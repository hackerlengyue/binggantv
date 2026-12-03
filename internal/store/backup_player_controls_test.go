package store

import (
	"strings"
	"testing"
)

func TestBackupUIStateAcceptsPlayerControlFields(t *testing.T) {
	valid := `{"allowVolumeBoost":true,"mouseWheelMode":"channel","loopMode":"single","playbackVolume":1.75}`
	if err := validateBackupSetting(uiStateSettingKey, valid); err != nil {
		t.Fatalf("valid Tier-2 player controls rejected: %v", err)
	}
	// A restored device may not have opted into the boost; the value itself is
	// still a valid number and the application clamps it on load.
	clampedOnLoad := `{"allowVolumeBoost":false,"mouseWheelMode":"volume","loopMode":"off","playbackVolume":2}`
	if err := validateBackupSetting(uiStateSettingKey, clampedOnLoad); err != nil {
		t.Fatalf("boost-off payload rejected: %v", err)
	}
}

func TestBackupUIStateRejectsInvalidPlayerControlEnums(t *testing.T) {
	cases := map[string]string{
		"mouseWheelMode": `{"mouseWheelMode":"scroll"}`,
		"loopMode":       `{"loopMode":"forever"}`,
	}
	for field, raw := range cases {
		err := validateBackupSetting(uiStateSettingKey, raw)
		if err == nil {
			t.Fatalf("%s accepted an invalid enum value", field)
		}
		if !strings.Contains(err.Error(), field) {
			t.Fatalf("%s error does not name the field: %v", field, err)
		}
	}
}
