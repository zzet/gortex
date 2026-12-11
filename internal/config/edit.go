package config

import "fmt"

type EditAckMode string

const (
	EditAckFull  EditAckMode = "full"
	EditAckLocal EditAckMode = "local"
)

// EditConfig controls the source mutation reply policy. Empty selects local:
// the reply returns once the edit is committed to disk, the edited file's own
// projection is exact and the watcher has admitted the change, while
// cross-file relations catch up in the background. Full, which waits for the
// whole admitted patch, is an explicit operator choice.
type EditConfig struct {
	Ack EditAckMode `mapstructure:"ack" yaml:"ack,omitempty"`
}

func (e EditConfig) AckMode() (EditAckMode, error) {
	switch e.Ack {
	case "", EditAckLocal:
		return EditAckLocal, nil
	case EditAckFull:
		return EditAckFull, nil
	default:
		return "", fmt.Errorf("config: edit.ack must be full or local, got %q", e.Ack)
	}
}
