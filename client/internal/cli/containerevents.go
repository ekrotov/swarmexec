// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"swarmshell/client/internal/agentcall"
	"swarmshell/client/internal/resolve"
	"swarmshell/internal/dockerfmt"
	pb "swarmshell/internal/pb"
)

// The log view shows what a container SAID. It said nothing about being killed
// for using too much memory, about failing its health probe for the last two
// minutes, or about the exit code it died with — because none of that is in the
// log stream, and none of it reaches the manager either: a task reads "running"
// while its container fails every probe.
//
// So the view subscribes to the container's own events on its node, over its
// own connection, and writes them into the same buffer as the log lines. An
// operator watching a crash loop sees the crash, in order, next to the output
// that preceded it.

// eventRetryMin/Max bound the reconnect backoff. This is a side channel: if it
// cannot connect, the logs must keep flowing regardless, so failures are quiet
// after the first one.
const (
	eventRetryMin = 2 * time.Second
	eventRetryMax = 30 * time.Second
)

// interestingEvents is an allowlist, and that is the point.
//
// Docker emits over twenty container actions, and several of them are caused by
// this tool: opening a shell produces exec_create, exec_start and attach, and a
// resize produces one event per keystroke-sized window change. Showing those
// would make the view report on itself — the operator would watch swarmshell
// narrate swarmshell. What is left is what the container did on its own.
var interestingEvents = map[string]bool{
	"die":     true,
	"kill":    true,
	"oom":     true,
	"restart": true,
	"start":   true,
	"stop":    true,
	"pause":   true,
	"unpause": true,
}

// watchContainerEvents streams one container's runtime events into note() until
// ctx ends. It never returns an error: this is an enrichment of the log view,
// and an agent that is too old to serve it, or a node that drops the
// connection, must not take the logs down with it.
// lifecycleEvents are the actions that mean "the container you are following is
// not the one you were following a moment ago". They wake the log follower so
// it re-checks immediately instead of sitting out the rest of its delay.
var lifecycleEvents = map[string]bool{
	"die": true, "kill": true, "oom": true, "restart": true, "start": true, "stop": true,
}

// watchContainerEvents streams one container's runtime events into note() until
// ctx ends. wake, when non-nil, is nudged on lifecycle events; it must be
// buffered, and a full buffer is simply skipped — one pending wake-up is as
// good as five.
func watchContainerEvents(ctx context.Context, ac *agentcall.Client, ep resolve.Endpoint, connectTimeout time.Duration, note func(string, noteTone), wake chan<- struct{}) {
	backoff := eventRetryMin
	reported := false
	for ctx.Err() == nil {
		err := streamContainerEvents(ctx, ac, ep, connectTimeout, note, wake)
		if ctx.Err() != nil {
			return
		}
		if err != nil && !reported {
			// Once, and only once. A node that keeps dropping the connection
			// would otherwise fill the log view with its own retries — the
			// output the operator actually came for.
			reported = true
			if agentTooOld(err) {
				note("container events unavailable — the agent on "+dockerfmt.OrDash(ep.NodeName)+
					" predates this feature (swarmshell init --force)", toneNeutral)
			} else {
				note("container events unavailable: "+err.Error(), toneNeutral)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > eventRetryMax {
			backoff = eventRetryMax
		}
	}
}

func streamContainerEvents(ctx context.Context, ac *agentcall.Client, ep resolve.Endpoint, connectTimeout time.Duration, note func(string, noteTone), wake chan<- struct{}) error {
	return ac.ContainerEvents(ctx, ep, connectTimeout, func(ev *pb.ContainerEvent) {
		if line, tone := describeContainerEventTone(ev); line != "" {
			note(line, tone)
		}
		if wake != nil && lifecycleEvents[ev.GetAction()] {
			select {
			case wake <- struct{}{}:
			default: // a wake-up is already pending; one is enough
			}
		}
	})
}

// noteTone is how strongly a note reads. The text carries the meaning; the
// tone only colours it, and the log view owns the colours so a note never
// ships markup of its own (review KOR-07).
type noteTone int

const (
	toneNeutral noteTone = iota
	toneGood
	toneWarn
	toneBad
)

// describeContainerEvent renders one event as a log-view note, or "" for the
// ones not worth a line.
func describeContainerEvent(ev *pb.ContainerEvent) string {
	line, _ := describeContainerEventTone(ev)
	return line
}

// describeContainerEventTone is describeContainerEvent with the tone the log
// view paints the line in.
func describeContainerEventTone(ev *pb.ContainerEvent) (string, noteTone) {
	action := ev.GetAction()

	// Health transitions carry the verdict in the action itself.
	if h := ev.GetHealth(); h != "" {
		switch h {
		case "healthy":
			return "● healthcheck passing", toneGood
		case "unhealthy":
			// The one an operator most needs beside the output: the container
			// is running, says nothing, and the manager still calls it healthy.
			return "● healthcheck FAILING", toneBad
		case "starting":
			return "● healthcheck starting", toneNeutral
		default:
			return "● healthcheck: " + h, toneNeutral
		}
	}

	if !interestingEvents[action] {
		return "", toneNeutral
	}
	switch action {
	case "oom":
		// Named explicitly because the usual evidence is a bare exit 137 and a
		// silent log, which reads like a crash of the program rather than the
		// kernel taking it away.
		return "✖ killed: out of memory", toneBad
	case "die":
		if code := ev.GetExitCode(); code != 0 {
			return fmt.Sprintf("✖ exited with code %d", code), toneBad
		}
		return "✖ exited (code 0)", toneWarn
	case "kill":
		return "✖ killed", toneWarn
	case "start":
		return "▶ started", toneGood
	case "restart":
		return "↻ restarted", toneWarn
	case "stop":
		return "■ stopped", toneWarn
	case "pause", "unpause":
		return strings.ToUpper(action[:1]) + action[1:] + "d", toneNeutral
	}
	return "", toneNeutral
}
