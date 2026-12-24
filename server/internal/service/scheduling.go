package service

import (
	"context"
	"time"
	pb "vgpu/api/v1"
	"vgpu/internal/biz"
)

type SchedulingService struct {
	scheduling *biz.SchedulingUsecase
}

func NewSchedulingService(scheduling *biz.SchedulingUsecase) *SchedulingService {
	return &SchedulingService{scheduling: scheduling}
}

func (s *SchedulingService) GetSchedulingPod(ctx context.Context, req *pb.GetSchedulingPodRequest) (*pb.SchedulingPodReply, error) {
	detail, err := s.scheduling.GetSchedulingPod(ctx, req.GetNamespace(), req.GetName(), req.GetUid())
	if err != nil {
		return nil, err
	}
	result := &pb.SchedulingPodReply{
		Pod: schedulingPodReply(detail.Pod), Events: []*pb.SchedulingEvent{}, EventStatus: detail.Events.Status,
		EventsIncomplete: detail.Events.Incomplete, EventsFetchedAt: schedulingTime(detail.Events.FetchedAt),
		NodeLock: schedulingNodeLockReply(detail.NodeLock), TargetNodeUid: detail.TargetNodeUID,
	}
	for _, event := range detail.Events.Items {
		result.Events = append(result.Events, &pb.SchedulingEvent{
			Uid: event.UID, Reason: event.Reason, Type: event.Type, Message: event.Message,
			Source: event.Source, LastObservedAt: schedulingTime(event.LastObservedAt), Count: event.Count,
			MessageTruncated: event.MessageTruncated,
		})
	}
	return result, nil
}

func schedulingTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.Format(time.RFC3339)
}

func schedulingNodeLockReply(lock *biz.SchedulingNodeLock) *pb.SchedulingNodeLock {
	if lock == nil {
		return nil
	}
	return &pb.SchedulingNodeLock{
		NodeName:        lock.NodeName,
		NodeUid:         lock.NodeUID,
		RawValue:        lock.RawValue,
		LockedAt:        schedulingTime(lock.LockedAt),
		HolderNamespace: lock.HolderNamespace,
		HolderPodName:   lock.HolderPodName,
		HolderStatus:    lock.HolderStatus,
		IsSelfPod:       lock.IsSelfPod,
	}
}

func schedulingPodReply(pod *biz.SchedulingPod) *pb.SchedulingPod {
	diagStage := pod.DiagnosticStage
	if diagStage == "" {
		diagStage = biz.ResolveDiagnosticStage(pod)
	}
	failureCode := pod.FailureCode
	if failureCode == "" {
		failureCode = biz.ClassifySchedulingFailureCode(diagStage, pod.BindFailureMessage)
	}
	result := &pb.SchedulingPod{
		Name: pod.Name, Namespace: pod.Namespace, Uid: pod.UID, CreatedAt: schedulingTime(pod.CreatedAt),
		SchedulerName: pod.SchedulerName, NodeName: pod.NodeName, Stage: pod.Stage,
		DiagnosticStage: diagStage, FailureCode: failureCode,
		ReasonCodes: pod.ReasonCodes, ReasonSource: pod.ReasonSource, TotalNodes: pod.TotalNodes,
		HasUnrecognizedClauses: pod.HasUnrecognizedClauses, Gates: pod.Gates,
		Preallocated: pod.Preallocated, PreallocatedNode: pod.PreallocatedNode, BindPhase: pod.BindPhase,
		LastFeedbackAt: schedulingTime(pod.LastFeedbackAt), BindFailureAt: schedulingTime(pod.BindFailureAt),
		BindFailureMessage:  pod.BindFailureMessage,
		AllocatedContainers: pod.AllocatedContainers,
		Requests:            []*pb.SchedulingContainerRequest{}, Constraints: []*pb.SchedulingConstraint{},
		ReasonBreakdown: []*pb.SchedulingReasonBreakdown{},
	}
	for _, entry := range pod.ReasonBreakdown {
		result.ReasonBreakdown = append(result.ReasonBreakdown, &pb.SchedulingReasonBreakdown{
			Code: entry.Code, Source: entry.Source, NodeCount: entry.NodeCount,
			CardNumerator: entry.CardNumerator, CardDenominator: entry.CardDenominator,
			ResourceName: entry.ResourceName, Background: entry.Background, RawClause: entry.RawClause,
			ClauseGroup: entry.ClauseGroup,
		})
	}
	if condition := pod.Condition; condition != nil {
		result.Condition = &pb.SchedulingCondition{Status: condition.Status, Reason: condition.Reason,
			Message: condition.Message, TransitionAt: schedulingTime(condition.TransitionAt), MessageTruncated: condition.MessageTruncated}
	}
	for _, request := range pod.Requests {
		item := &pb.SchedulingContainerRequest{Container: request.Container, ContainerKind: request.ContainerKind}
		for _, resource := range request.Resources {
			entry := &pb.SchedulingResource{Name: resource.Name, Value: resource.Value, Unit: resource.Unit, Kind: resource.Kind, Vendor: resource.Vendor}
			if template := resource.AscendTemplate; template != nil {
				entry.AscendTemplate = &pb.SchedulingAscendTemplate{Name: template.Name, AiCorePercent: template.AICorePercent}
			}
			item.Resources = append(item.Resources, entry)
		}
		result.Requests = append(result.Requests, item)
	}
	for _, constraint := range pod.Constraints {
		result.Constraints = append(result.Constraints, &pb.SchedulingConstraint{Name: constraint.Name, Value: constraint.Value, Kind: constraint.Kind})
	}
	return result
}
