package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Rollout actions mirror `kubectl argo rollouts` (v1.10): spec changes go to
// the object, status changes to its /status subresource, both as JSON merge
// patches. Each action is refused unless the Rollout is in a state where it
// makes sense, so a stale page cannot, say, abort a finished release.

type RolloutAction string

const (
	ActionPause       RolloutAction = "pause"
	ActionResume      RolloutAction = "resume"
	ActionSkip        RolloutAction = "skip"
	ActionPromoteFull RolloutAction = "promote-full"
	ActionAbort       RolloutAction = "abort"
	ActionRetry       RolloutAction = "retry"
)

var actionVerbs = map[RolloutAction]string{
	ActionPause:       "paused the rollout",
	ActionResume:      "resumed the rollout",
	ActionSkip:        "skipped the current step",
	ActionPromoteFull: "promoted the rollout fully",
	ActionAbort:       "aborted the rollout",
	ActionRetry:       "retried the aborted rollout",
}

type Patches struct {
	Spec   map[string]any // nil when unchanged
	Status map[string]any // nil when unchanged
}

var errNotApplicable = errors.New("not applicable")

func planAction(action RolloutAction, ro *Rollout) (Patches, error) {
	running := inProgress(ro)
	refuse := func(why string) (Patches, error) {
		return Patches{}, fmt.Errorf("%w: %s", errNotApplicable, why)
	}
	unpause := func(p *Patches) {
		if ro.Spec.Paused {
			p.Spec = map[string]any{"spec": map[string]any{"paused": false}}
		}
	}

	switch action {
	case ActionPause:
		if !running || ro.Status.Abort {
			return refuse("there is no rollout in progress")
		}
		if ro.Spec.Paused {
			return refuse("the rollout is already paused")
		}
		return Patches{Spec: map[string]any{"spec": map[string]any{"paused": true}}}, nil

	case ActionResume:
		// Lift a person's pause but keep waiting out a timed pause step;
		// skipping that is what Skip is for.
		var keep []PauseCondition
		for _, pc := range ro.Status.PauseConditions {
			if pc.Reason == "CanaryPauseStep" {
				keep = append(keep, pc)
			}
		}
		cleared := len(keep) != len(ro.Status.PauseConditions)
		if !ro.Spec.Paused && !cleared {
			return refuse("the rollout is not paused")
		}
		var p Patches
		unpause(&p)
		if cleared {
			var conds any // null clears the field
			if len(keep) > 0 {
				conds = keep
			}
			p.Status = map[string]any{"status": map[string]any{"pauseConditions": conds}}
		}
		return p, nil

	case ActionSkip:
		if !running || ro.Status.Abort {
			return refuse("there is no rollout in progress")
		}
		if ro.Spec.Strategy.Canary == nil {
			return refuse("only canary rollouts have steps")
		}
		idx, steps := stepIndex(ro), len(ro.Spec.Strategy.Canary.Steps)
		if idx >= steps {
			return refuse("the rollout is on its last step")
		}
		idx++
		p := Patches{Status: map[string]any{"status": map[string]any{"pauseConditions": nil, "currentStepIndex": idx}}}
		unpause(&p)
		return p, nil

	case ActionPromoteFull:
		if !running || ro.Status.Abort {
			return refuse("there is no rollout in progress")
		}
		p := Patches{Status: map[string]any{"status": map[string]any{"pauseConditions": nil, "promoteFull": true}}}
		unpause(&p)
		return p, nil

	case ActionAbort:
		if !running {
			return refuse("there is no rollout in progress")
		}
		if ro.Status.Abort {
			return refuse("the rollout is already aborted")
		}
		return Patches{Status: map[string]any{"status": map[string]any{"abort": true}}}, nil

	case ActionRetry:
		if !ro.Status.Abort {
			return refuse("only an aborted rollout can be retried")
		}
		return Patches{Status: map[string]any{"status": map[string]any{"abort": false}}}, nil
	}
	return refuse("unknown action " + string(action))
}

// newPromotion builds a Promotion the way Kargo's own API names them:
// <stage>.<ulid>.<short freight>. The ULID keeps them in creation order.
func newPromotion(project, stage, freight string, now time.Time) Promotion {
	short := freight
	if len(short) > 7 {
		short = short[:7]
	}
	var p Promotion
	p.APIVersion = "kargo.akuity.io/v1alpha1"
	p.Kind = "Promotion"
	p.Metadata.Name = strings.ToLower(fmt.Sprintf("%s.%s.%s", stage, newULID(now), short))
	p.Metadata.Namespace = project
	p.Spec.Stage = stage
	p.Spec.Freight = freight
	return p
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newULID returns a 26-character ULID: 48 bits of milliseconds, 80 random bits.
func newULID(now time.Time) string {
	var b [16]byte
	ms := uint64(now.UnixMilli())
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms)
		ms >>= 8
	}
	_, _ = rand.Read(b[6:])
	// 128 bits -> 26 base32 characters, most significant first.
	out := make([]byte, 26)
	var hi, lo uint64
	for i := 0; i < 8; i++ {
		hi = hi<<8 | uint64(b[i])
		lo = lo<<8 | uint64(b[i+8])
	}
	for i := 25; i >= 0; i-- {
		out[i] = crockford[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(out)
}
