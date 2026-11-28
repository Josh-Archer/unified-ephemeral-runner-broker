package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

const storageRetryDelay = 5 * time.Minute

type claimProvisioningState int

const (
	claimProvisioning claimProvisioningState = iota + 1
	claimProvisioningFailed
)

func (b *Backend) storageUnavailable(now time.Time) bool {
	b.storageMu.Lock()
	defer b.storageMu.Unlock()
	return now.Before(b.storageRetryAt)
}

func (b *Backend) admitStorageProbe(pod string, now time.Time) bool {
	b.storageMu.Lock()
	defer b.storageMu.Unlock()
	if now.Before(b.storageRetryAt) {
		return false
	}
	if !b.storageRetryAt.IsZero() {
		// Allow one real runner to test storage after the cooldown. A
		// successful API create alone says nothing about PVC provisioning.
		b.storageProbe = pod
		b.storageRetryAt = now.Add(storageRetryDelay)
	}
	return true
}

func (b *Backend) blockStorage(now time.Time) {
	b.storageMu.Lock()
	defer b.storageMu.Unlock()
	b.storageRetryAt = now.Add(storageRetryDelay)
	b.storageProbe = ""
}

func (b *Backend) observeStorageProbe(pod string, running bool) {
	b.storageMu.Lock()
	defer b.storageMu.Unlock()
	if running && pod == b.storageProbe {
		b.storageRetryAt = time.Time{}
		b.storageProbe = ""
	}
}

type pvcList struct {
	Items []struct {
		Metadata struct {
			UID               string            `json:"uid"`
			CreationTimestamp time.Time         `json:"creationTimestamp"`
			DeletionTimestamp string            `json:"deletionTimestamp"`
			Annotations       map[string]string `json:"annotations"`
			OwnerReferences   []struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
				UID  string `json:"uid"`
			} `json:"ownerReferences"`
		} `json:"metadata"`
		Spec struct {
			StorageClass string `json:"storageClassName"`
			VolumeName   string `json:"volumeName"`
		} `json:"spec"`
		Status struct {
			Phase string `json:"phase"`
		} `json:"status"`
	} `json:"items"`
}

type pvcEventList struct {
	Items []struct {
		Reason         string    `json:"reason"`
		FirstTimestamp time.Time `json:"firstTimestamp"`
		EventTime      time.Time `json:"eventTime"`
		InvolvedObject struct {
			Kind string `json:"kind"`
			UID  string `json:"uid"`
		} `json:"involvedObject"`
	} `json:"items"`
}

func (b *Backend) getStorageInventory(ctx context.Context, path string, dst any) error {
	code, body, err := b.api.Do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("get %s: status %d: %s", path, code, kubeMessage(body))
	}
	return json.Unmarshal(body, dst)
}

func (b *Backend) storageStates(ctx context.Context, namespace string, classes map[string]bool, pods podList, now time.Time, timeout time.Duration) (map[string]claimProvisioningState, error) {
	pending := map[string]string{}
	for _, pod := range pods.Items {
		if !b.ownsPod(pod.Metadata.Labels, pod.Metadata.Name) || pod.Metadata.DeletionTimestamp != "" {
			continue
		}
		b.observeStorageProbe(namespace+"/"+pod.Metadata.Name, pod.Status.Phase == "Running")
		if pod.Status.Phase == "Pending" && pod.Metadata.UID != "" {
			pending[pod.Metadata.UID] = pod.Metadata.Name
		}
	}
	if len(pending) == 0 {
		return nil, nil
	}

	base := "/api/v1/namespaces/" + url.PathEscape(namespace)
	var claims pvcList
	if err := b.getStorageInventory(ctx, base+"/persistentvolumeclaims", &claims); err != nil {
		return nil, err
	}
	type claimAttempt struct {
		podUID   string
		selected time.Time
	}
	attempts := map[string]claimAttempt{}
	for _, claim := range claims.Items {
		if !classes[claim.Spec.StorageClass] || claim.Status.Phase != "Pending" ||
			claim.Spec.VolumeName != "" || claim.Metadata.DeletionTimestamp != "" || claim.Metadata.UID == "" {
			continue
		}
		for _, owner := range claim.Metadata.OwnerReferences {
			if owner.Kind != "Pod" || pending[owner.UID] != owner.Name || owner.Name == "" {
				continue
			}
			attempt := claimAttempt{podUID: owner.UID}
			if claim.Metadata.Annotations["volume.kubernetes.io/selected-node"] != "" {
				attempt.selected = claim.Metadata.CreationTimestamp
			}
			attempts[claim.Metadata.UID] = attempt
			break
		}
	}
	if len(attempts) == 0 {
		return nil, nil
	}

	var events pvcEventList
	if err := b.getStorageInventory(ctx, base+"/events?fieldSelector="+url.QueryEscape("involvedObject.kind=PersistentVolumeClaim"), &events); err != nil {
		return nil, err
	}
	states := map[string]claimProvisioningState{}
	started := map[string]time.Time{}
	for _, event := range events.Items {
		uid := event.InvolvedObject.UID
		attempt, ok := attempts[uid]
		if !ok || event.InvolvedObject.Kind != "PersistentVolumeClaim" {
			continue
		}
		switch event.Reason {
		case "ProvisioningFailed":
			states[attempt.podUID] = claimProvisioningFailed
		case "Provisioning":
			stamp := event.FirstTimestamp
			if stamp.IsZero() {
				stamp = event.EventTime
			}
			if stamp.After(started[uid]) {
				started[uid] = stamp
			}
		}
	}
	for uid, attempt := range attempts {
		since := started[uid]
		if since.IsZero() {
			since = attempt.selected
		}
		if since.IsZero() || states[attempt.podUID] == claimProvisioningFailed {
			continue
		}
		states[attempt.podUID] = claimProvisioning
		if now.Sub(since) >= timeout {
			states[attempt.podUID] = claimProvisioningFailed
		}
	}
	return states, nil
}
