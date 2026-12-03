package dlna

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// OpenHomePlaylistServiceType is the service type of the OpenHome Playlist
// service. OpenHome renderers (Linn streamers, BubbleUPnP's OpenHome renderers
// and most hi-fi network players) control playback through this playlist
// service instead of the UPnP AVTransport service.
const OpenHomePlaylistServiceType = "urn:av-openhome-org:service:Playlist:1"

// openHomeMediaRendererType is the OpenHome device type answered by renderers
// that present the playlist control surface.
const openHomeMediaRendererType = "urn:av-openhome-org:device:MediaRenderer:1"

// OpenHomeDeleteAll empties the renderer's playlist. A cast must not call it:
// the playlist belongs to the user, and cleanup removes only the cast-owned
// entry through OpenHomeDeleteID.
func (c *Client) OpenHomeDeleteAll(ctx context.Context, controlURL string) error {
	return c.openHomeAction(ctx, controlURL, "DeleteAll", "")
}

// OpenHomeInsert appends uri to the renderer's playlist after the track with
// afterID (zero inserts at the start of an empty playlist) and returns the ID
// the renderer assigned to the new track. metadata is a DIDL-Lite document.
func (c *Client) OpenHomeInsert(ctx context.Context, controlURL string, afterID uint64, uri, metadata string) (uint64, error) {
	message, err := c.call(ctx, controlURL, OpenHomePlaylistServiceType, "Insert",
		soapArgument("AfterId", strconv.FormatUint(afterID, 10))+
			soapArgument("Uri", uri)+
			soapArgument("Metadata", metadata))
	if err != nil {
		return 0, err
	}
	if message.Inner == "" {
		return 0, fmt.Errorf("Insert response has no track ID")
	}
	newID, err := message.Element.singleScalarChildText("NewId")
	if err != nil {
		return 0, fmt.Errorf("invalid Insert track ID: %w", err)
	}
	id, err := strconv.ParseUint(strings.TrimSpace(newID), 10, 32)
	if err != nil || id == 0 {
		return 0, fmt.Errorf("invalid Insert track ID %q", newID)
	}
	return id, nil
}

// OpenHomeSeekID selects the playlist entry with the given track ID. Per the
// OpenHome Playlist:1 service the track is chosen with SeekId; Play, Pause and
// Stop take no arguments.
func (c *Client) OpenHomeSeekID(ctx context.Context, controlURL string, entryID uint64) error {
	return c.openHomeAction(ctx, controlURL, "SeekId", soapArgument("Value", strconv.FormatUint(entryID, 10)))
}

func (c *Client) openHomeSeekSecondAbsolute(ctx context.Context, controlURL string, target time.Duration) error {
	seconds := target / time.Second
	if target < 0 || seconds > 1<<32-1 {
		return fmt.Errorf("seek position outside OpenHome range")
	}
	return c.openHomeAction(ctx, controlURL, "SeekSecondAbsolute", soapArgument("Value", strconv.FormatInt(int64(seconds), 10)))
}

func (c *Client) openHomeID(ctx context.Context, controlURL string) (uint64, error) {
	message, err := c.call(ctx, controlURL, OpenHomePlaylistServiceType, "Id", "")
	if err != nil {
		return 0, err
	}
	// A track ID authorizes a Stop, so it must be one unambiguous scalar. The
	// legacy first-Value rule let a renderer return two Value elements and make
	// the ownership check disagree with the baseline decoder.
	value, err := message.Element.singleScalarChildText("Value")
	if err != nil {
		return 0, fmt.Errorf("invalid current track ID: %w", err)
	}
	id, err := strconv.ParseUint(strings.TrimSpace(value), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid current track ID: %w", err)
	}
	return id, nil
}

// OpenHomeDeleteID removes a single playlist entry, leaving the rest of the
// renderer's playlist untouched.
func (c *Client) OpenHomeDeleteID(ctx context.Context, controlURL string, entryID uint64) error {
	return c.openHomeAction(ctx, controlURL, "DeleteId", soapArgument("Value", strconv.FormatUint(entryID, 10)))
}

// OpenHomeTransportState reports the playlist's current transport state, such
// as Stopped, Playing, Paused or Buffering.
func (c *Client) OpenHomeTransportState(ctx context.Context, controlURL string) (string, error) {
	message, err := c.call(ctx, controlURL, OpenHomePlaylistServiceType, "TransportState", "")
	if err != nil {
		return "", err
	}
	if message.Inner == "" {
		return "", fmt.Errorf("TransportState response has no value")
	}
	return strings.TrimSpace(message.childText("Value")), nil
}

// OpenHomePlay starts playback at the playlist's current track. Play takes no
// arguments in the OpenHome Playlist:1 service.
func (c *Client) OpenHomePlay(ctx context.Context, controlURL string) error {
	return c.openHomeAction(ctx, controlURL, "Play", "")
}

// OpenHomePause pauses the playlist's current track. Pause takes no arguments.
func (c *Client) OpenHomePause(ctx context.Context, controlURL string) error {
	return c.openHomeAction(ctx, controlURL, "Pause", "")
}

// OpenHomeStop stops the playlist. Stop takes no arguments.
func (c *Client) OpenHomeStop(ctx context.Context, controlURL string) error {
	return c.openHomeAction(ctx, controlURL, "Stop", "")
}

func (c *Client) openHomeAction(ctx context.Context, controlURL, action, arguments string) error {
	_, err := c.call(ctx, controlURL, OpenHomePlaylistServiceType, action, arguments)
	return err
}

// playDevice starts playback on a renderer, routing OpenHome Playlist-only
// devices through their playlist service.
func (c *Client) playDevice(ctx context.Context, device Device) error {
	ctx = device.withPeerPin(ctx)
	if device.usesOpenHomePlaylist() {
		return c.OpenHomePlay(ctx, device.OpenHomePlaylistControlURL)
	}
	return c.PlayWithService(ctx, device.AVTransportURL, device.AVTransportService())
}

// pauseDevice pauses a renderer, routing OpenHome Playlist-only devices
// through their playlist service.
func (c *Client) pauseDevice(ctx context.Context, device Device) error {
	ctx = device.withPeerPin(ctx)
	if device.usesOpenHomePlaylist() {
		return c.OpenHomePause(ctx, device.OpenHomePlaylistControlURL)
	}
	return c.PauseWithService(ctx, device.AVTransportURL, device.AVTransportService())
}

func (c *Client) ownsOpenHomeEntry(ctx context.Context, controlURL string, entryID uint64) (bool, error) {
	if entryID == 0 {
		return false, nil
	}
	currentID, err := c.openHomeID(ctx, controlURL)
	return err == nil && currentID == entryID, err
}

// stopPlayback ends playback on a renderer. An OpenHome playlist may already
// have advanced to a track that belongs to someone else.
func (c *Client) stopPlayback(ctx context.Context, device Device, entryID uint64) error {
	ctx = device.withPeerPin(ctx)
	if device.usesOpenHomePlaylist() {
		controlURL := device.OpenHomePlaylistControlURL
		owned, err := c.ownsOpenHomeEntry(ctx, controlURL, entryID)
		if err != nil || !owned {
			return err
		}
		return c.OpenHomeStop(ctx, controlURL)
	}
	return c.StopWithService(ctx, device.AVTransportURL, device.AVTransportService())
}
