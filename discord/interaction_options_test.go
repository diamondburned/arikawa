package discord_test

import (
	"testing"

	"github.com/diamondburned/arikawa/v3/discord"
	"github.com/diamondburned/arikawa/v3/utils/json"
)

func TestUnmarshalAttachmentOption(t *testing.T) {
	var opts struct {
		File discord.AttachmentID `discord:"file"`
	}

	o := discord.CommandInteractionOptions{
		{
			Type:  discord.AttachmentOptionType,
			Name:  "file",
			Value: json.Raw(`"881564342103388170"`),
		},
	}

	if err := o.Unmarshal(&opts); err != nil {
		t.Fatal("failed to unmarshal attachment option:", err)
	}
	if want := discord.AttachmentID(881564342103388170); opts.File != want {
		t.Fatalf("attachment has wrong ID: got %v, want %v", opts.File, want)
	}
}
