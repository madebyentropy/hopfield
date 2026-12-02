package cliflags

import (
	"testing"

	"github.com/spf13/cobra"
)

func TestInt32SettingChecksWidth(t *testing.T) {
	for _, input := range []struct {
		value string
		valid bool
	}{{"2", true}, {"2147483647", true}, {"2147483648", false}, {"-2147483649", false}} {
		t.Run(input.value, func(t *testing.T) {
			var options struct {
				Connections int32 `name:"connections" env:"TNLD_FIXTURE_CONNECTIONS"`
			}
			command := &cobra.Command{Use: "fixture"}
			Bind(command, &options, false)
			err := command.ParseFlags([]string{"--connections=" + input.value})
			if (err == nil) != input.valid {
				t.Fatal("integer-width validation changed", input.value, err)
			}
		})
	}
}
