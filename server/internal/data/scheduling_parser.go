package data

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"vgpu/internal/biz"

	corev1 "k8s.io/api/core/v1"
)

const maxRawClauseBytes = 256

// Canonical order for ReasonCodes (preserved for backwards-compatible consumers).
var hamiSchedulingReasons = []string{
	"CardInsufficientMemory",
	"CardInsufficientCore",
	"CardComputeUnitsExhausted",
	"CardTimeSlicingExhausted",
	"NodeInsufficientDevice",
	"AllocatedCardsInsufficientRequest",
	"CardTypeMismatch",
	"CardUuidMismatch",
	"CardNotHealth",
	"CardUnhealthy",
	"CardCordoned",
	"ExclusiveDeviceAllocateConflict",
	"NumaNotFit",
	"CardMigTopologyInfeasible",
	"ResourceQuotaNotFit",
	"CardNotFoundCustomFilterRule",
	"ModeNotFit",
	"GPULinkNotFit",
	"CardAppClassMismatch",
	"CardQosPolicyMismatch",
	"CoreLimitOutOfRange",
	"NodeUnregistered",
	"NodeUsageUnavailable",
	"DeviceTypeNotFound",
	"ExtenderUnavailable",
}

var hamiCodeSet = func() map[string]bool {
	m := make(map[string]bool, len(hamiSchedulingReasons))
	for _, code := range hamiSchedulingReasons {
		m[code] = true
	}
	return m
}()

var kubeSchedulingReasons = []string{
	"NoNodesAvailable",
	"InsufficientCPU",
	"InsufficientHostMemory",
	"InsufficientEphemeralStorage",
	"ExtendedResourceUnavailable",
	"PVCNotFound",
	"UntoleratedTaint",
	"NodeAffinity",
	"TopologySpread",
	"UnboundPVC",
	"VolumeNodeAffinity",
	"NodeUnschedulable",
	"NodeNotReady",
	"PodAffinity",
	"TooManyPods",
	"HostPortConflict",
}

var (
	schedulingHeaderPattern   = regexp.MustCompile(`(?i)^0/(\d+)\s+nodes(?:\s+are\s+available)?(?::\s*|\.?$)`)
	postFilterSuffixPattern   = regexp.MustCompile(`(?i)(?:^|[.;\s])(?:no new claims to deallocate(?:\b|$)|preemption:)`)
	leadingNodeCountPattern   = regexp.MustCompile(`^(\d+)\s+(.+)$`)
	hamiCardRatioCodePattern  = regexp.MustCompile(`^(\d+)/(\d+)\s+([A-Za-z][A-Za-z0-9_]*)\.?$`)
	insufficientClausePattern = regexp.MustCompile(`(?i)^insufficient\s+([a-z0-9][a-z0-9_./-]*)\.?$`)
	missingPVC                = regexp.MustCompile(`(?i)\bpersistentvolumeclaims?\s+["'][^"'\r\n]+["']\s+not\s+found\b`)
	extenderHTTPPattern       = regexp.MustCompile(`(?i)(?:^|\b)(?:post|get)\s+["']https?://[^"'\r\n]+["']\s*:|error\s+calling\s+extender|unexpected\s+status\s+code\s+5\d\d`)
)

type parsedSchedulingMessage struct {
	TotalNodes            int32
	ReasonCodes           []string
	ReasonSource          string
	Breakdown             []biz.SchedulingReasonBreakdown
	HasUnrecognizedClause bool
}

// schedulingReasons preserves the compact (codes, source) signature for tests and callers.
func schedulingReasons(message string, resourceNames map[corev1.ResourceName]struct{}) ([]string, string) {
	parsed := parseSchedulingMessage(message, "", resourceNames)
	return parsed.ReasonCodes, parsed.ReasonSource
}

// parseSchedulingMessage parses a kube-scheduler PodScheduled condition message
// using clause-level grammar instead of flat regex tokenization, so taint values
// or arbitrary strings like "{lab.hami.io/block: CardInsufficientMemory}" never
// falsely match HAMi card-level codes.
func parseSchedulingMessage(message, schedulerName string, resourceNames map[corev1.ResourceName]struct{}) parsedSchedulingMessage {
	trimmed := strings.TrimSpace(message)
	if trimmed == "" {
		return parsedSchedulingMessage{ReasonSource: "unknown"}
	}

	body := stripPostFilterSuffix(trimmed)
	var (
		totalNodes int32
		hasHeader  bool
	)
	if match := schedulingHeaderPattern.FindStringSubmatchIndex(body); match != nil {
		hasHeader = true
		if n, err := strconv.Atoi(body[match[2]:match[3]]); err == nil && n >= 0 {
			totalNodes = int32(n)
		}
		body = strings.TrimSpace(body[match[1]:])
	}
	body = strings.TrimRight(body, ". \t\r\n")
	if !hasHeader && isExtenderErrorClause(body) && !isSingleNativeSchedulingClause(body, resourceNames) {
		raw, _ := boundedSchedulingText(body, maxRawClauseBytes)
		src := extenderErrorSource(body, schedulerName)
		return parsedSchedulingMessage{
			ReasonCodes:  []string{"ExtenderUnavailable"},
			ReasonSource: src,
			Breakdown: []biz.SchedulingReasonBreakdown{{
				Code:      "ExtenderUnavailable",
				Source:    src,
				RawClause: raw,
			}},
		}
	}
	if body == "" {
		if hasHeader && totalNodes == 0 {
			raw, _ := boundedSchedulingText(trimmed, maxRawClauseBytes)
			return parsedSchedulingMessage{
				TotalNodes:   0,
				ReasonCodes:  []string{"NoNodesAvailable"},
				ReasonSource: "kubernetes",
				Breakdown: []biz.SchedulingReasonBreakdown{{
					Code:      "NoNodesAvailable",
					Source:    "kubernetes",
					RawClause: raw,
				}},
			}
		}
		return parsedSchedulingMessage{
			TotalNodes:            totalNodes,
			ReasonCodes:           []string{"UnknownSchedulingReason"},
			ReasonSource:          "unknown",
			HasUnrecognizedClause: true,
		}
	}

	segments := splitSchedulingClauses(body)
	rawEntries := make([]biz.SchedulingReasonBreakdown, 0, len(segments))
	var (
		currentHAMiNodeCount int32
		currentHAMiGroup     int32
		nextHAMiGroup        int32
		hasUnrecognized      bool
	)

	for _, seg := range segments {
		seg = strings.TrimSpace(strings.TrimRight(seg, "."))
		if seg == "" {
			continue
		}
		var nodeCount int32
		hasExplicitCount := false
		rest := seg
		// A leading "<N> <rest>" is a kube-scheduler node count prefix unless it starts with "<k>/<n>".
		if match := leadingNodeCountPattern.FindStringSubmatch(seg); match != nil {
			if n, err := strconv.Atoi(match[1]); err == nil && n > 0 {
				nodeCount = int32(n)
				hasExplicitCount = true
				rest = strings.TrimSpace(match[2])
			}
		}

		// Classify Kubernetes clauses first so embedded taint/label strings never bleed into HAMi codes.
		if entry, ok := matchKubernetesClause(rest, nodeCount, resourceNames); ok {
			currentHAMiNodeCount = 0
			currentHAMiGroup = 0
			rawEntries = append(rawEntries, entry)
			continue
		}

		// Next classify HAMi clauses in exact clause position.
		if entry, ok := matchHAMiClause(rest, nodeCount, schedulerName); ok {
			if hasExplicitCount {
				currentHAMiNodeCount = nodeCount
				nextHAMiGroup++
				currentHAMiGroup = nextHAMiGroup
				entry.ClauseGroup = currentHAMiGroup
			} else if currentHAMiNodeCount > 0 {
				// HAMi joins multiple per-node reasons with ", " (or "; "), e.g.
				// "2 1/8 AllocatedCardsInsufficientRequest, 7/8 CardInsufficientMemory".
				entry.NodeCount = currentHAMiNodeCount
				entry.ClauseGroup = currentHAMiGroup
			} else {
				if currentHAMiGroup == 0 {
					nextHAMiGroup++
					currentHAMiGroup = nextHAMiGroup
				}
				entry.ClauseGroup = currentHAMiGroup
			}
			rawEntries = append(rawEntries, entry)
			continue
		}

		currentHAMiNodeCount = 0
		currentHAMiGroup = 0
		hasUnrecognized = true
	}

	if len(rawEntries) == 0 {
		return parsedSchedulingMessage{
			TotalNodes:            totalNodes,
			ReasonCodes:           []string{"UnknownSchedulingReason"},
			ReasonSource:          "unknown",
			HasUnrecognizedClause: true,
		}
	}

	// Demote cluster-wide non-candidate clauses when at least one candidate node reached
	// HAMi filtering (which only runs after K8s affinity/taint/schedulable filters pass)
	// or failed on requested accelerator extended-resource fit.
	hasAnyHAMi := false
	hasTargetHAMi := false
	hasExtendedResource := false
	for _, entry := range rawEntries {
		if entry.Source == "hami" {
			hasAnyHAMi = true
			if isTargetHAMiReason(entry) {
				hasTargetHAMi = true
			}
		}
		if entry.Code == "ExtendedResourceUnavailable" && entry.Source == "kubernetes" {
			hasExtendedResource = true
		}
	}
	if hasAnyHAMi || hasExtendedResource {
		for i := range rawEntries {
			if isDemotableBackgroundReason(rawEntries[i], hasTargetHAMi) {
				rawEntries[i].Background = true
			}
		}
	}

	breakdown := aggregateBreakdown(rawEntries)
	codes, source := collectCodesAndSource(breakdown)
	return parsedSchedulingMessage{
		TotalNodes:            totalNodes,
		ReasonCodes:           codes,
		ReasonSource:          source,
		Breakdown:             breakdown,
		HasUnrecognizedClause: hasUnrecognized,
	}
}

func stripPostFilterSuffix(message string) string {
	loc := postFilterSuffixPattern.FindStringIndex(message)
	if loc == nil {
		return message
	}
	return strings.TrimSpace(message[:loc[0]])
}

// splitSchedulingClauses splits top-level clauses on ',' and ';' while preserving
// delimiters inside braces ({taint: val}), brackets, parentheses, and quotes.
func splitSchedulingClauses(body string) []string {
	var (
		parts                 []string
		start                 int
		brace, paren, bracket int
		quote                 byte
	)
	for i := 0; i < len(body); i++ {
		ch := body[i]
		if quote != 0 {
			if ch == '\\' && i+1 < len(body) {
				i++
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"':
			quote = ch
		case '\'':
			// Only treat single quote as opening quote when not part of an English contraction like "didn't".
			if i == 0 || !isASCIIAlpha(body[i-1]) {
				quote = ch
			}
		case '{':
			brace++
		case '}':
			if brace > 0 {
				brace--
			}
		case '(':
			paren++
		case ')':
			if paren > 0 {
				paren--
			}
		case '[':
			bracket++
		case ']':
			if bracket > 0 {
				bracket--
			}
		case ',', ';':
			if brace == 0 && paren == 0 && bracket == 0 {
				parts = append(parts, body[start:i])
				start = i + 1
			}
		}
	}
	if start <= len(body) {
		parts = append(parts, body[start:])
	}
	return parts
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func matchHAMiClause(clause string, nodeCount int32, schedulerName string) (biz.SchedulingReasonBreakdown, bool) {
	cleaned := strings.TrimSpace(strings.TrimRight(clause, "."))
	if cleaned == "" {
		return biz.SchedulingReasonBreakdown{}, false
	}
	raw, _ := boundedSchedulingText(cleaned, maxRawClauseBytes)

	entry := biz.SchedulingReasonBreakdown{Source: "hami", NodeCount: nodeCount, RawClause: raw}
	if match := hamiCardRatioCodePattern.FindStringSubmatch(cleaned); match != nil {
		if !hamiCodeSet[match[3]] {
			return biz.SchedulingReasonBreakdown{}, false
		}
		num, _ := strconv.Atoi(match[1])
		denom, _ := strconv.Atoi(match[2])
		entry.Code, entry.CardNumerator, entry.CardDenominator = match[3], int32(num), int32(denom)
	} else {
		lower := strings.ToLower(cleaned)
		switch {
		case hamiCodeSet[cleaned]:
			entry.Code = cleaned
		case lower == "node unregistered":
			entry.Code = "NodeUnregistered"
		case lower == "node usage unavailable":
			entry.Code = "NodeUsageUnavailable"
		case lower == "device type not found" || strings.HasPrefix(lower, "device type not found:"):
			entry.Code = "DeviceTypeNotFound"
		case strings.HasPrefix(lower, "core limit out of range"):
			entry.Code = "CoreLimitOutOfRange"
		case isExtenderErrorClause(cleaned):
			entry.Code = "ExtenderUnavailable"
		default:
			return biz.SchedulingReasonBreakdown{}, false
		}
	}
	if entry.Code == "ExtenderUnavailable" {
		entry.Source = extenderErrorSource(cleaned, schedulerName)
	}
	return entry, true
}

var (
	extenderURLPattern = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)
)

func isExtenderErrorClause(cleaned string) bool {
	if cleaned == "" {
		return false
	}
	if extenderHTTPPattern.MatchString(cleaned) {
		return true
	}
	lower := strings.ToLower(cleaned)
	if strings.Contains(lower, "extender") && (strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "connection refused") || strings.Contains(lower, "failed")) {
		return true
	}
	return false
}

func isSingleNativeSchedulingClause(body string, resourceNames map[corev1.ResourceName]struct{}) bool {
	if _, ok := matchKubernetesClause(body, 0, resourceNames); ok {
		return true
	}
	if match := leadingNodeCountPattern.FindStringSubmatch(body); match != nil {
		if n, err := strconv.Atoi(match[1]); err == nil && n > 0 {
			if _, ok := matchKubernetesClause(strings.TrimSpace(match[2]), int32(n), resourceNames); ok {
				return true
			}
		}
	}
	return false
}

// extenderErrorSource attributes an extender transport failure to "hami" only when
// the parsed extender URL identifies HAMi's own extender endpoint (/filter or /bind on a
// hami/vgpu service host label, or hami-scheduler's documented loopback sidecar on port 443/80).
// Unrelated third-party extenders remain neutral ("kubernetes").
func extenderErrorSource(clause, schedulerName string) string {
	rawURL := extenderURLPattern.FindString(clause)
	if rawURL == "" {
		lower := strings.ToLower(clause)
		if hasWholeIdentifier(lower, "hami-scheduler") || hasWholeIdentifier(lower, "vgpu-scheduler") {
			return "hami"
		}
		return "kubernetes"
	}
	u, err := url.Parse(strings.TrimRight(rawURL, `.,;:`))
	if err != nil {
		return "kubernetes"
	}
	cleanPath := strings.TrimSuffix(strings.ToLower(u.Path), "/")
	if cleanPath != "/filter" && cleanPath != "/bind" {
		return "kubernetes"
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "kubernetes"
	}
	firstLabel, _, _ := strings.Cut(host, ".")
	if isHAMiSchedulerServiceLabel(firstLabel) {
		return "hami"
	}
	if strings.EqualFold(strings.TrimSpace(schedulerName), "hami-scheduler") &&
		(host == "127.0.0.1" || host == "localhost" || host == "::1") {
		port := u.Port()
		if port == "" || port == "443" || port == "80" {
			return "hami"
		}
	}
	return "kubernetes"
}

func isHAMiSchedulerServiceLabel(label string) bool {
	for _, suffix := range []string{"hami-scheduler", "vgpu-scheduler", "hami-vgpu-scheduler"} {
		if label == suffix || strings.HasSuffix(label, "-"+suffix) {
			return true
		}
	}
	return false
}

func hasWholeIdentifier(s, target string) bool {
	isIdentChar := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-' || b == '_'
	}
	for offset := 0; offset < len(s); {
		idx := strings.Index(s[offset:], target)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(target)
		leftOK := start == 0 || !isIdentChar(s[start-1])
		rightOK := end == len(s) || !isIdentChar(s[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
	return false
}

func isBindEndpointTransportError(message string) bool {
	rawURL := extenderURLPattern.FindString(message)
	if rawURL == "" {
		return false
	}
	u, err := url.Parse(strings.TrimRight(rawURL, `.,;:`))
	if err != nil {
		return false
	}
	return strings.TrimSuffix(strings.ToLower(u.Path), "/") == "/bind"
}

func isNodeNotReadyTaintClause(lower string) bool {
	if !strings.Contains(lower, "untolerated taint") {
		return false
	}
	for _, key := range []string{
		"{node.kubernetes.io/not-ready:",
		"{node.kubernetes.io/not-ready}",
		"{node.kubernetes.io/unreachable:",
		"{node.kubernetes.io/unreachable}",
	} {
		if strings.Contains(lower, key) {
			return true
		}
	}
	return false
}

func matchKubernetesClause(clause string, nodeCount int32, resourceNames map[corev1.ResourceName]struct{}) (biz.SchedulingReasonBreakdown, bool) {
	cleaned := strings.TrimSpace(strings.TrimRight(clause, "."))
	if cleaned == "" {
		return biz.SchedulingReasonBreakdown{}, false
	}
	raw, _ := boundedSchedulingText(cleaned, maxRawClauseBytes)

	if match := insufficientClausePattern.FindStringSubmatch(cleaned); match != nil {
		name := strings.TrimRight(match[1], ".")
		switch strings.ToLower(name) {
		case "cpu":
			return biz.SchedulingReasonBreakdown{Code: "InsufficientCPU", Source: "kubernetes", NodeCount: nodeCount, ResourceName: "cpu", RawClause: raw}, true
		case "memory":
			return biz.SchedulingReasonBreakdown{Code: "InsufficientHostMemory", Source: "kubernetes", NodeCount: nodeCount, ResourceName: "memory", RawClause: raw}, true
		case "ephemeral-storage":
			return biz.SchedulingReasonBreakdown{Code: "InsufficientEphemeralStorage", Source: "kubernetes", NodeCount: nodeCount, ResourceName: "ephemeral-storage", RawClause: raw}, true
		default:
			if _, configured := resourceNames[corev1.ResourceName(name)]; configured {
				return biz.SchedulingReasonBreakdown{Code: "ExtendedResourceUnavailable", Source: "kubernetes", NodeCount: nodeCount, ResourceName: name, RawClause: raw}, true
			}
			return biz.SchedulingReasonBreakdown{}, false
		}
	}

	if missingPVC.MatchString(cleaned) {
		return biz.SchedulingReasonBreakdown{Code: "PVCNotFound", Source: "kubernetes", NodeCount: nodeCount, RawClause: raw}, true
	}

	lower := strings.ToLower(cleaned)
	if isNodeNotReadyTaintClause(lower) {
		return biz.SchedulingReasonBreakdown{Code: "NodeNotReady", Source: "kubernetes", NodeCount: nodeCount, RawClause: raw}, true
	}
	for _, item := range []struct{ phrase, code string }{
		{"no nodes available to schedule pods", "NoNodesAvailable"},
		{"untolerated taint", "UntoleratedTaint"},
		{"didn't match pod's node affinity/selector", "NodeAffinity"},
		{"didn't match pod topology spread constraints", "TopologySpread"},
		{"unbound immediate persistentvolumeclaims", "UnboundPVC"},
		{"volume node affinity conflict", "VolumeNodeAffinity"},
		{"were unschedulable", "NodeUnschedulable"},
		{"were not ready", "NodeNotReady"},
		{"didn't match pod affinity rules", "PodAffinity"},
		{"didn't match pod anti-affinity rules", "PodAffinity"},
		{"didn't satisfy existing pods anti-affinity rules", "PodAffinity"},
		{"too many pods", "TooManyPods"},
		{"didn't have free ports", "HostPortConflict"},
	} {
		if strings.Contains(lower, item.phrase) {
			return biz.SchedulingReasonBreakdown{Code: item.code, Source: "kubernetes", NodeCount: nodeCount, RawClause: raw}, true
		}
	}
	return biz.SchedulingReasonBreakdown{}, false
}

// isTargetHAMiReason reports whether an entry proves the Pod reached target-vendor
// HAMi filtering (so CPU node unregistered and non-candidate Insufficient <gpu-key>
// clauses can be demoted to background). Upstream HAMi emits bare NodeInsufficientDevice
// (never with a card ratio) when a node has fewer physical cards of the requested vendor
// than requested, so it must remain a target primary reason rather than background noise.
func isTargetHAMiReason(entry biz.SchedulingReasonBreakdown) bool {
	if entry.Source != "hami" {
		return false
	}
	switch entry.Code {
	case "NodeUnregistered", "NodeUsageUnavailable", "DeviceTypeNotFound", "ExtenderUnavailable":
		return false
	default:
		return true
	}
}

func isDemotableBackgroundReason(entry biz.SchedulingReasonBreakdown, hasTargetHAMi bool) bool {
	switch entry.Code {
	case "NodeAffinity", "UntoleratedTaint", "NodeUnschedulable":
		return true
	case "NodeUnregistered", "ExtendedResourceUnavailable":
		return hasTargetHAMi
	default:
		return false
	}
}

func aggregateBreakdown(entries []biz.SchedulingReasonBreakdown) []biz.SchedulingReasonBreakdown {
	// Only retain ClauseGroup on multi-clause HAMi groups so identical standalone HAMi
	// clauses can still aggregate while multi-reason node groups never cross-pair.
	groupCounts := make(map[int32]int, len(entries))
	for _, entry := range entries {
		if entry.ClauseGroup > 0 {
			groupCounts[entry.ClauseGroup]++
		}
	}
	type key struct {
		code            string
		source          string
		cardNumerator   int32
		cardDenominator int32
		resourceName    string
		background      bool
		clauseGroup     int32
	}
	index := make(map[key]int, len(entries))
	out := make([]biz.SchedulingReasonBreakdown, 0, len(entries))
	for _, entry := range entries {
		if entry.ClauseGroup > 0 && groupCounts[entry.ClauseGroup] < 2 {
			entry.ClauseGroup = 0
		}
		k := key{
			code:            entry.Code,
			source:          entry.Source,
			cardNumerator:   entry.CardNumerator,
			cardDenominator: entry.CardDenominator,
			resourceName:    entry.ResourceName,
			background:      entry.Background,
			clauseGroup:     entry.ClauseGroup,
		}
		if idx, exists := index[k]; exists {
			out[idx].NodeCount += entry.NodeCount
			continue
		}
		index[k] = len(out)
		out = append(out, entry)
	}
	return out
}

func collectCodesAndSource(breakdown []biz.SchedulingReasonBreakdown) ([]string, string) {
	present := make(map[string]bool, len(breakdown))
	hami, kube := false, false
	for _, entry := range breakdown {
		present[entry.Code] = true
		switch entry.Source {
		case "hami":
			hami = true
		case "kubernetes":
			kube = true
		}
	}
	codes := make([]string, 0, len(present))
	for _, code := range hamiSchedulingReasons {
		if present[code] {
			codes = append(codes, code)
		}
	}
	for _, code := range kubeSchedulingReasons {
		if present[code] {
			codes = append(codes, code)
		}
	}
	switch {
	case hami && kube:
		return codes, "mixed"
	case hami:
		return codes, "hami"
	case kube:
		return codes, "kubernetes"
	default:
		return []string{"UnknownSchedulingReason"}, "unknown"
	}
}
