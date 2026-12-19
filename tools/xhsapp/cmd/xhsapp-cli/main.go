// Command xhsapp-cli replays one imagefeed request through an exported App
// profile and a signer bridge, then prints the Live Photo streams with their
// audio-track metadata highlighted.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jiuhunwl/short_videos/tools/xhsapp"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	profilePath := flag.String("profile", "", "path to the exported device profile JSON")
	signerCmd := flag.String("signer", "", `signer bridge command line, e.g. "java -jar xhs-signer.jar --profile profile.json"`)
	noteID := flag.String("note-id", "", "note id to request through /api/sns/v1/note/imagefeed")
	baseURL := flag.String("base-url", xhsapp.DefaultBaseURL, "API origin")
	asJSON := flag.Bool("json", false, "print the extracted Live Photo streams as JSON")
	timeout := flag.Duration("timeout", 60*time.Second, "overall request timeout")
	flag.Parse()

	if strings.TrimSpace(*profilePath) == "" || strings.TrimSpace(*signerCmd) == "" || strings.TrimSpace(*noteID) == "" {
		flag.Usage()
		return errors.New("xhsapp-cli: -profile, -signer and -note-id are required")
	}
	profile, err := xhsapp.LoadProfile(*profilePath)
	if err != nil {
		return err
	}
	signer, err := xhsapp.NewBridgeSigner(xhsapp.BridgeConfig{
		Command: withSignerHMAC(splitCommand(*signerCmd), profile.HMAC),
		Timeout: 45 * time.Second,
	})
	if err != nil {
		return err
	}
	defer signer.Close()

	client, err := xhsapp.NewClient(xhsapp.ClientConfig{
		Profile: profile,
		Signer:  signer,
		BaseURL: *baseURL,
	})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	data, env, err := client.ImageFeed(ctx, xhsapp.ImageFeedParams{NoteID: *noteID})
	if err != nil {
		return err
	}
	streams := xhsapp.ExtractLivePhotoStreams(data)
	audio := xhsapp.FilterAudioStreams(streams)

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(streams)
	}

	fmt.Printf("imagefeed ok: note=%s http=%d attempts=%d images=%d\n", data.NoteID, env.HTTPStatus, env.Attempts, len(data.ImagesList))
	fmt.Printf("live photo streams: %d (with audio: %d)\n", len(streams), len(audio))
	for i, s := range streams {
		audioDesc := "no"
		if s.HasAudio {
			audioDesc = fmt.Sprintf("yes(ch=%s bitrate=%d codec=%s)", channelsLabel(s.AudioChannels), s.AudioBitrate, orDash(s.AudioCodec))
		}
		fmt.Printf("  [%d] %s %dx%d %.1fs audio=%s stream_type=%d desc=%s\n", i, s.Codec, s.Width, s.Height, float64(s.DurationMS)/1000, audioDesc, s.StreamType, orDash(s.StreamDesc))
		fmt.Printf("      %s\n", s.URL)
	}
	return nil
}

func channelsLabel(ch *int) string {
	if ch == nil {
		return "?"
	}
	return fmt.Sprintf("%d", *ch)
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// withSignerHMAC seeds the native signer with the profile's rolling main_hmac
// when the command drives the bundled XhsBridge (and the user did not already
// pass --hmac explicitly).
func withSignerHMAC(cmd []string, hmac string) []string {
	hmac = strings.TrimSpace(hmac)
	if hmac == "" || len(cmd) == 0 {
		return cmd
	}
	hasBridge := false
	for _, arg := range cmd {
		if strings.Contains(arg, "XhsBridge") {
			hasBridge = true
			break
		}
	}
	if !hasBridge {
		return cmd
	}
	for _, arg := range cmd {
		if arg == "--hmac" {
			return cmd
		}
	}
	out := append([]string(nil), cmd...)
	return append(out, "--hmac", hmac)
}

// splitCommand splits a command line on whitespace, honouring double quotes.
func splitCommand(line string) []string {
	var (
		out   []string
		cur   strings.Builder
		quote bool
	)
	for _, r := range line {
		switch {
		case r == '"':
			quote = !quote
		case (r == ' ' || r == '\t') && !quote:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}
