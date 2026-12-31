package main

import (
	"encoding/json"
	"time"
)

// Only the fields the portal reads are declared; everything else in these
// API objects is ignored when decoding.

type OwnerReference struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type ObjectMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace,omitempty"`
	UID               string            `json:"uid,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	CreationTimestamp time.Time         `json:"creationTimestamp"`
	OwnerReferences   []OwnerReference  `json:"ownerReferences,omitempty"`
}

// --- Argo Rollouts ---

type PauseCondition struct {
	Reason    string    `json:"reason"`
	StartTime time.Time `json:"startTime"`
}

type RolloutCondition struct {
	Type               string    `json:"type"`
	Status             string    `json:"status"`
	Reason             string    `json:"reason"`
	LastTransitionTime time.Time `json:"lastTransitionTime"`
	LastUpdateTime     time.Time `json:"lastUpdateTime"`
}

type RunStatus struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type WeightDestination struct {
	Weight          int32  `json:"weight"`
	PodTemplateHash string `json:"podTemplateHash"`
}

type Rollout struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     struct {
		Replicas *int32 `json:"replicas"`
		Paused   bool   `json:"paused"`
		Template struct {
			Spec struct {
				Containers []struct {
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
		Strategy struct {
			Canary *struct {
				StableService string                       `json:"stableService"`
				CanaryService string                       `json:"canaryService"`
				Steps         []map[string]json.RawMessage `json:"steps"`
				// AbortScaleDownDelaySeconds is how long an aborted canary's
				// pods keep running; nil means Argo Rollouts' 30 s.
				AbortScaleDownDelaySeconds *int32 `json:"abortScaleDownDelaySeconds"`
			} `json:"canary"`
		} `json:"strategy"`
	} `json:"spec"`
	Status struct {
		Phase             string             `json:"phase"`
		Message           string             `json:"message"`
		Abort             bool               `json:"abort"`
		AbortedAt         *time.Time         `json:"abortedAt"`
		PromoteFull       bool               `json:"promoteFull"`
		CurrentStepIndex  *int32             `json:"currentStepIndex"`
		CurrentPodHash    string             `json:"currentPodHash"`
		StableRS          string             `json:"stableRS"`
		PauseConditions   []PauseCondition   `json:"pauseConditions"`
		Replicas          int32              `json:"replicas"`
		UpdatedReplicas   int32              `json:"updatedReplicas"`
		ReadyReplicas     int32              `json:"readyReplicas"`
		AvailableReplicas int32              `json:"availableReplicas"`
		Conditions        []RolloutCondition `json:"conditions"`
		Duration          *struct {
			CompletionStatus string     `json:"completionStatus"`
			RolloutStartedAt *time.Time `json:"rolloutStartedAt"`
			FinishedAt       *time.Time `json:"finishedAt"`
		} `json:"duration"`
		Canary struct {
			Weights *struct {
				Canary WeightDestination `json:"canary"`
				Stable WeightDestination `json:"stable"`
			} `json:"weights"`
			CurrentBackgroundAnalysisRunStatus *RunStatus `json:"currentBackgroundAnalysisRunStatus"`
			CurrentStepAnalysisRunStatus       *RunStatus `json:"currentStepAnalysisRunStatus"`
		} `json:"canary"`
	} `json:"status"`
}

type Measurement struct {
	Phase      string     `json:"phase"`
	Value      string     `json:"value"`
	Message    string     `json:"message"`
	StartedAt  *time.Time `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
}

type AnalysisRun struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     struct {
		Metrics []struct {
			Name             string `json:"name"`
			SuccessCondition string `json:"successCondition"`
		} `json:"metrics"`
	} `json:"spec"`
	Status struct {
		Phase         string `json:"phase"`
		Message       string `json:"message"`
		MetricResults []struct {
			Name         string        `json:"name"`
			Phase        string        `json:"phase"`
			Message      string        `json:"message"`
			Measurements []Measurement `json:"measurements"`
		} `json:"metricResults"`
	} `json:"status"`
}

type AnalysisRunList struct {
	Items []AnalysisRun `json:"items"`
}

type ReplicaSet struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     struct {
		Template struct {
			Spec struct {
				Containers []struct {
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

type ReplicaSetList struct {
	Items []ReplicaSet `json:"items"`
}

// --- core/v1 Pod ---

type Pod struct {
	Metadata ObjectMeta `json:"metadata"`
	Status   struct {
		Phase string `json:"phase"`
		PodIP string `json:"podIP"`
	} `json:"status"`
}

type PodList struct {
	Items []Pod `json:"items"`
}

// --- core/v1 Event ---

type ObjectReference struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Namespace  string `json:"namespace,omitempty"`
	UID        string `json:"uid,omitempty"`
}

type Event struct {
	Metadata struct {
		GenerateName      string    `json:"generateName,omitempty"`
		Namespace         string    `json:"namespace,omitempty"`
		CreationTimestamp time.Time `json:"creationTimestamp,omitempty"`
	} `json:"metadata"`
	APIVersion     string          `json:"apiVersion,omitempty"`
	Kind           string          `json:"kind,omitempty"`
	InvolvedObject ObjectReference `json:"involvedObject"`
	Reason         string          `json:"reason"`
	Message        string          `json:"message"`
	Type           string          `json:"type"`
	Count          int32           `json:"count,omitempty"`
	FirstTimestamp *time.Time      `json:"firstTimestamp,omitempty"`
	LastTimestamp  *time.Time      `json:"lastTimestamp,omitempty"`
	EventTime      *time.Time      `json:"eventTime,omitempty"`
	Source         struct {
		Component string `json:"component,omitempty"`
	} `json:"source"`
	ReportingComponent string `json:"reportingComponent,omitempty"`
	ReportingInstance  string `json:"reportingInstance,omitempty"`
}

type EventList struct {
	Items []Event `json:"items"`
}

// when returns the most recent time an event was seen.
func (e Event) when() time.Time {
	for _, t := range []*time.Time{e.LastTimestamp, e.EventTime, e.FirstTimestamp} {
		if t != nil && !t.IsZero() {
			return *t
		}
	}
	return e.Metadata.CreationTimestamp
}

// --- Kargo ---

type FreightRef struct {
	Name string `json:"name"`
}

type FreightOrigin struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type FreightImage struct {
	RepoURL string `json:"repoURL"`
	Tag     string `json:"tag"`
	Digest  string `json:"digest"`
}

type Freight struct {
	Metadata     ObjectMeta     `json:"metadata"`
	Alias        string         `json:"alias"`
	DiscoveredAt *time.Time     `json:"discoveredAt"`
	Images       []FreightImage `json:"images"`
	Status       struct {
		VerifiedIn  map[string]json.RawMessage `json:"verifiedIn"`
		ApprovedFor map[string]json.RawMessage `json:"approvedFor"`
		CurrentlyIn map[string]json.RawMessage `json:"currentlyIn"`
	} `json:"status"`
}

type FreightList struct {
	Items []Freight `json:"items"`
}

type PromotionStatus struct {
	Phase   string `json:"phase"`
	Message string `json:"message"`
}

type Stage struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     struct {
		RequestedFreight []struct {
			Sources struct {
				Direct bool     `json:"direct"`
				Stages []string `json:"stages"`
				// RequiredSoakTime is how long the build must have run
				// in an upstream environment, such as "2m".
				RequiredSoakTime string `json:"requiredSoakTime"`
			} `json:"sources"`
		} `json:"requestedFreight"`
	} `json:"spec"`
	Status struct {
		AutoPromotionEnabled        bool                       `json:"autoPromotionEnabled"`
		EffectiveAutoPromotionHolds map[string]json.RawMessage `json:"effectiveAutoPromotionHolds"`
		FreightHistory              []struct {
			Items map[string]FreightRef `json:"items"`
		} `json:"freightHistory"`
		Health *struct {
			Status string `json:"status"`
		} `json:"health"`
		CurrentPromotion *struct {
			Name    string     `json:"name"`
			Freight FreightRef `json:"freight"`
		} `json:"currentPromotion"`
		LastPromotion *struct {
			Name    string           `json:"name"`
			Freight FreightRef       `json:"freight"`
			Status  *PromotionStatus `json:"status"`
		} `json:"lastPromotion"`
	} `json:"status"`
}

type Promotion struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec struct {
		Stage   string `json:"stage"`
		Freight string `json:"freight"`
	} `json:"spec"`
	Status *PromotionStatus `json:"status,omitempty"`
}

type PromotionList struct {
	Items []Promotion `json:"items"`
}
