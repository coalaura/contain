package main

import (
	"context"
	"errors"

	"github.com/coalaura/contain/internal/sessionwire"
	"github.com/coalaura/plain/minimal"
)

func (owner *imageSupervisor) startupStep(message string) {
	owner.mutex.Lock()
	defer owner.mutex.Unlock()

	if owner.startup == nil {
		owner.startup = make([]string, 0, 16)
	}

	owner.startup = append(owner.startup, message)

	if owner.progress != nil {
		close(owner.progress)
	}

	owner.progress = make(chan struct{})
}

func (owner *imageSupervisor) waitForStartup(ctx context.Context, client *imageSession, hotplug <-chan struct{}) error {
	if channelClosed(owner.boot) || channelClosed(hotplug) {
		return nil
	}

	for {
		if channelClosed(client.stop) {
			return context.Canceled
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		owner.mutex.Lock()

		if owner.progress == nil {
			owner.progress = make(chan struct{})
		}

		changed := owner.progress
		message := ""

		if client.startupIndex < len(owner.startup) {
			message = owner.startup[client.startupIndex]
			client.startupIndex++
		}

		owner.mutex.Unlock()

		// Replay stages missed during supervisor discovery, without letting a
		// slow frontend block VM startup or another session's progress.
		if message != "" {
			err := client.output.Write(sessionwire.Frame{Kind: "progress", Data: []byte(message)})
			if err != nil {
				return err
			}

			continue
		}

		select {
		case <-changed:
		case <-hotplug:
			return nil
		case <-owner.boot:
			return nil
		case <-client.stop:
			return context.Canceled
		case <-owner.stopped:
			if owner.result != nil {
				return owner.result
			}

			return errors.New("image VM stopped before becoming ready")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func logStartupStep(timer *minimal.Timer, message string) {
	timer.Step(message)

	if imageOwner != nil {
		imageOwner.startupStep(message)
	}
}
