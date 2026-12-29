package api

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// maySetUp says whether a key has everything that the set-up needs.
func maySetUp(session identity.Session) bool {
	return mayUse(session, "change_settings") && mayUse(session, "change_library") && mayUse(session, "change_folder")
}

// setUpPrompt is what a person says who chooses "Set up this gallery" in their program.
func setUpPrompt(context.Context, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: setUpText}}}}, nil
}

const setUpText = `Help me to set up this photo gallery.

Begin with check_setup, and tell me in a few sentences how far it is. Leave out what is done already. Then go through these with me, in this order. Ask about one thing at a time, say what you would choose and why, and wait for my answer before you change anything.

1. Folders. Look with check_folders at what there is, and ask which folders have my photos.
2. What stays out. Settle this before you add a folder, because everything else in it comes in. Look for security cameras, screenshots, covers of music and films, pictures from messengers, scans of documents, and folders of programs, and ask me about each kind that you find. Try the rules on real paths before you use them. Then add the folder together with its rules.
3. This computer. Say what it has and what suits it: the format and quality of previews, large ones in advance or not, how much of the computer to use while photos come in, the largest file, the space for copies while photos come in, how often to look for new photos.
4. The time zone of my library, and a map. A map from the internet tells its server which areas we look at.
5. Search by meaning, faces and descriptions. Say what each of them is good for, what it asks of this computer, and whether photos leave the house. I decide that, on a page of the gallery.
6. Who else uses the gallery, which libraries they see, whether they may change something, and whether they see where photos were taken.

Passwords, keys, signing in to Nextcloud and permission for photos to leave the house are mine to give. Never ask me for a password or a key. Give me the address of the page instead, wait until I say that I am done, and look with check_setup whether it worked.

If something fails, tell me what the gallery says. At the end, call check_setup again and sum up what we have decided, what the gallery is still working on, and what is left for later.`
