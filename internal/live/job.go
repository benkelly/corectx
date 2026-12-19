package live

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/benkelly/corectx/internal/analyse"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The same rules as the schema of the custom resource. An operator can change the schema,
// so the controller checks each field again before it builds a Job.
var (
	podName       = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
	containerName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	processName   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._+-]*$`)
	kinds         = []string{"ping", "stats", "stacks", "core", "profile"}
)

// check refuses what the admission policy refuses and the controller can see itself. The
// policy may have been missing when the request was admitted.
func (r *Request) check() error {
	if err := r.Spec.Validate(); err != nil {
		return err
	}
	switch a := r.Spec.Approval; {
	case len(r.OwnerReferences) > 0:
		return errors.New("a request cannot have an owner reference")
	case len(r.Finalizers) > 0:
		return errors.New("a request cannot have a finalizer")
	case a != nil && a.By == r.Spec.Requester && !a.BreakGlass:
		return errors.New("the requester approved the request without breakGlass")
	}
	return nil
}

// Validate checks the fields with the rules of the schema.
func (s Spec) Validate() error {
	switch {
	case s.Requester == "" || len(s.Requester) > 512:
		return errors.New("requester must have 1 to 512 characters")
	case len(s.Pod) > 253 || !podName.MatchString(s.Pod):
		return fmt.Errorf("pod %q is not a pod name", s.Pod)
	case s.Container != "" && (len(s.Container) > 63 || !containerName.MatchString(s.Container)):
		return fmt.Errorf("container %q is not a container name", s.Container)
	case s.Process != "" && (len(s.Process) > 64 || !processName.MatchString(s.Process)):
		return fmt.Errorf("process %q is not a process name", s.Process)
	case !slices.Contains(kinds, s.Kind):
		return fmt.Errorf("kind %q is not one of %v", s.Kind, kinds)
	case s.Seconds != 0 && (s.Kind != "stats" && s.Kind != "profile" || s.Seconds < 1 || s.Seconds > 60):
		return errors.New("seconds is only for stats and profile, from 1 to 60")
	case s.Full && s.Kind != "stats":
		return errors.New("full is only for stats")
	case len(s.Reason) > 500:
		return errors.New("reason has more than 500 characters")
	case s.Approval != nil && (s.Approval.By == "" || len(s.Approval.By) > 512 || len(s.Approval.PodUID) > 64):
		return errors.New("approval has a bad by or podUID")
	}
	return nil
}

// capabilities returns the Linux capabilities of the Job for a kind, from the table in
// "The controller" of docs/design.md. Every other capability is dropped.
func capabilities(s Spec) []corev1.Capability {
	trace := []corev1.Capability{"DAC_READ_SEARCH", "SYS_PTRACE"}
	switch {
	case s.Kind == "ping", s.Kind == "stats" && !s.Full:
		return nil
	case s.Kind == "profile":
		return append(trace, "PERFMON")
	case stops(s.Kind):
		// KILL sends SIGCONT to a target, with any user ID, that a dead debugger left stopped.
		// DAC_OVERRIDE lets gdb open /proc/<pid>/mem of a target with another user ID.
		return append(trace, "KILL", "DAC_OVERRIDE")
	}
	return trace
}

// deadline returns the time limit of the Job for a kind, in seconds.
func deadline(s Spec) int64 {
	switch s.Kind {
	case "ping":
		return 60
	case "core":
		return coreDeadlineSeconds
	}
	return int64(max(s.Seconds, 10)) + 60
}

// job returns the Job for one request on the node of pod. Its name comes from the UID of
// the request, so a second create after a restart fails instead of running twice.
func (c *Controller) job(r *Request, pod *corev1.Pod, owner analyse.Owner) *batchv1.Job {
	no, yes := false, true
	zero, ttl, dl := int32(0), int32(3600), deadline(r.Spec)
	disk := scratchSize
	switch r.Spec.Kind {
	case "core":
		// The pod and its scratch folder go 60 s after the Job ends, not after an hour.
		disk, ttl = coreScratch(c.maxCore()), 60
	case "stats":
		disk = statsScratch
	}
	podSec := &corev1.PodSecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}
	if len(capabilities(r.Spec)) == 0 {
		// As root with no capabilities, a Job could still read /proc/<pid>/environ of each
		// root container on the node that dropped all capabilities.
		nobody := int64(65534)
		podSec.RunAsNonRoot, podSec.RunAsUser, podSec.RunAsGroup = &yes, &nobody, &nobody
	}
	labels := map[string]string{
		"app.kubernetes.io/name":      "corectx",
		"app.kubernetes.io/component": "inspect",
		labelRequest:                  string(r.UID),
		labelPod:                      string(pod.UID),
		labelNode:                     nodeKey(pod.Spec.NodeName),
		labelStops:                    strconv.FormatBool(stops(r.Spec.Kind)),
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "corectx-inspect-" + string(r.UID), Namespace: c.Namespace, Labels: labels,
			Annotations: map[string]string{"corectx.dev/request": r.Namespace + "/" + r.Name}},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &zero,
			ActiveDeadlineSeconds:   &dl,
			TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					NodeName:                     pod.Spec.NodeName,
					HostPID:                      true,
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: &no,
					EnableServiceLinks:           &no,
					SecurityContext:              podSec,
					Tolerations:                  []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
					Containers: []corev1.Container{{
						Name:  "inspect",
						Image: c.Image,
						Args:  []string{"corectx", "inspect", r.Spec.Kind},
						Env:   c.jobEnv(r, pod, owner),
						SecurityContext: &corev1.SecurityContext{
							Privileged:               &no,
							AllowPrivilegeEscalation: &no,
							ReadOnlyRootFilesystem:   &yes,
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}, Add: capabilities(r.Spec)},
						},
						Resources:                jobResources(r.Spec, disk),
						VolumeMounts:             jobMounts(r.Spec),
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
					}},
					Volumes: jobVolumes(r.Spec, disk),
				},
			},
		},
	}
}

// nodeKey is the label value for a node. A node name can have 253 characters, and a label
// value 63, so the label holds a hash of the name.
func nodeKey(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:16])
}

// badCoreBudget is set when a core Job has no usable liveness budget. "0" means no
// probe. Any other value must be a duration. A failed container choice is not "0".
func badCoreBudget(j *batchv1.Job) string {
	if len(j.Spec.Template.Spec.Containers) == 0 {
		return ""
	}
	for _, v := range j.Spec.Template.Spec.Containers[0].Env {
		if v.Name != "CORECTX_LIVE_LIVENESS_BUDGET" || v.Value == "0" {
			continue
		}
		if _, err := time.ParseDuration(v.Value); err != nil {
			return v.Value
		}
	}
	return ""
}

// jobEnv tells the Job where to write its result.
func (c *Controller) jobEnv(r *Request, pod *corev1.Pod, owner analyse.Owner) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"}}},
		{Name: "CORECTX_LIVE_ID", Value: ResultID(r)},
		{Name: "CORECTX_LIVE_NAMESPACE", Value: r.Namespace},
		{Name: "CORECTX_LIVE_POD", Value: r.Spec.Pod},
		{Name: "CORECTX_LIVE_REQUEST", Value: r.Name},
		{Name: "CORECTX_LIVE_OWNER_KIND", Value: owner.Kind},
		{Name: "CORECTX_LIVE_OWNER_NAME", Value: owner.Name},
	}
	var name, id string
	var pickErr error
	if r.Spec.Kind != "ping" {
		// The controller checked the choice before it built the Job. One pick here.
		// A second pick that fails must not become a budget of 0.
		name, id, pickErr = PickContainer(pod, r.Spec.Container)
		seconds := r.Spec.Seconds
		if seconds == 0 {
			seconds = 10
		}
		env = append(env,
			corev1.EnvVar{Name: "CORECTX_LIVE_CONTAINER", Value: name},
			corev1.EnvVar{Name: "CORECTX_LIVE_CONTAINER_ID", Value: id},
			corev1.EnvVar{Name: "CORECTX_LIVE_IMAGE_ID", Value: imageID(pod, name)},
			corev1.EnvVar{Name: "CORECTX_LIVE_PROCESS", Value: r.Spec.Process},
			corev1.EnvVar{Name: "CORECTX_LIVE_SECONDS", Value: strconv.Itoa(seconds)},
			corev1.EnvVar{Name: "CORECTX_LIVE_FULL", Value: strconv.FormatBool(r.Spec.Full)},
			// The Job starts after this time, so its real deadline is not earlier.
			corev1.EnvVar{Name: "CORECTX_LIVE_DEADLINE", Value: c.Now().Add(time.Duration(deadline(r.Spec)) * time.Second).UTC().Format(time.RFC3339)})
	}
	if stops(r.Spec.Kind) {
		env = append(env, corev1.EnvVar{Name: "CORECTX_LIVE_MAX_PAUSE", Value: c.MaxPause.String()})
	}
	if r.Spec.Kind == "core" {
		// 0 means no probe, and the Job allows the dump. A failed choice is not that.
		budget := "0"
		if pickErr != nil {
			budget = "error"
		} else if b, ok := livenessBudget(pod, name); ok {
			budget = b.String()
		}
		env = append(env,
			corev1.EnvVar{Name: "CORECTX_LIVE_MAX_CORE_SIZE", Value: resource.NewQuantity(c.maxCore(), resource.BinarySI).String()},
			corev1.EnvVar{Name: "CORECTX_LIVE_DUMP_RATE", Value: resource.NewQuantity(c.dumpRate(), resource.BinarySI).String()},
			corev1.EnvVar{Name: "CORECTX_LIVE_LIVENESS_BUDGET", Value: budget})
	}
	if scratch(r.Spec) {
		env = append(env, corev1.EnvVar{Name: "HOME", Value: "/tmp"}) // dlv and perf write under $HOME
	}
	if c.Names && (r.Spec.Kind == "stacks" || r.Spec.Kind == "core") {
		env = append(env, corev1.EnvVar{Name: "CORECTX_BASELINES_NAMES", Value: "true"})
	}
	if c.S3.Endpoint == "" {
		return env
	}
	key := func(k string) *corev1.EnvVarSource {
		return &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: c.S3.Secret}, Key: k}}
	}
	return append(env,
		corev1.EnvVar{Name: "S3_ENDPOINT", Value: c.S3.Endpoint},
		corev1.EnvVar{Name: "S3_BUCKET", Value: c.S3.Bucket},
		corev1.EnvVar{Name: "S3_SECURE", Value: c.S3.Secure},
		corev1.EnvVar{Name: "S3_ACCESS_KEY", ValueFrom: key(c.S3.KeyPrefix + "access-key")},
		corev1.EnvVar{Name: "S3_SECRET_KEY", ValueFrom: key(c.S3.KeyPrefix + "secret-key")})
}

// scratchSize is the size of /tmp for stacks and profile: the limits of DefaultLimits,
// and room for the debugger or perf.data. A core Job uses coreScratch.
var scratchSize = resource.MustParse("3Gi")

// statsScratch is the size of /tmp for stats with full: one executable of at most 512 MiB,
// the BL1 hash limit and the copy limit of CopyExe, with a margin.
var statsScratch = resource.MustParse("1Gi")

// coreScratchPad is room past the core and one copied file, for gdb.
const coreScratchPad = 512 << 20

// dumpRate is live.dumpRate. 0 means 128 MiB each second, the measured worst case.
func (c *Controller) dumpRate() int64 {
	if c.DumpRate > 0 {
		return c.DumpRate
	}
	return 128 << 20
}

// maxCore is live.maxCoreSize. 0 means the default of 2 GiB.
func (c *Controller) maxCore() int64 {
	if c.MaxCoreSize > 0 {
		return c.MaxCoreSize
	}
	return 2 << 30
}

// coreScratch is the emptyDir size of a core Job: live.maxCoreSize, the per-file copy
// limit, and coreScratchPad. With the defaults, that is 3.5 GiB. The kubelet counts a
// sparse core by its data, so live.maxCoreSize covers the core (make e2e-kind checks it).
func coreScratch(maxCore int64) resource.Quantity {
	return *resource.NewQuantity(maxCore+DefaultLimits.File+coreScratchPad, resource.BinarySI)
}

// scratch is true for the kinds that copy the mapped files into /tmp. stats with full
// copies them for the build of the executable.
func scratch(s Spec) bool { return stops(s.Kind) || s.Kind == "profile" || s.Kind == "stats" && s.Full }

// jobResources sets small requests and the real limits. With limits only, the requests
// equal them, and the kubelet of a full node, where a person wants a snapshot most,
// rejects the Job.
func jobResources(s Spec, disk resource.Quantity) corev1.ResourceRequirements {
	small := corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")}
	if !scratch(s) {
		return corev1.ResourceRequirements{Requests: small, Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")}}
	}
	small[corev1.ResourceEphemeralStorage] = resource.MustParse("100Mi")
	return corev1.ResourceRequirements{Requests: small, Limits: corev1.ResourceList{
		corev1.ResourceMemory:           resource.MustParse("1Gi"),
		corev1.ResourceEphemeralStorage: disk,
	}}
}

func jobMounts(s Spec) []corev1.VolumeMount {
	if !scratch(s) {
		return nil
	}
	return []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}
}

func jobVolumes(s Spec, disk resource.Quantity) []corev1.Volume {
	if !scratch(s) {
		return nil
	}
	return []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &disk}}}}
}
