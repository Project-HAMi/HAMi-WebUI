package service

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"
	pb "vgpu/api/v1"
	"vgpu/internal/biz"

	kratosjson "github.com/go-kratos/kratos/v2/encoding/json"
)

type schedulingTestRepository struct {
	pods []*biz.SchedulingPod
}

func (r *schedulingTestRepository) ListSchedulingPods(context.Context) ([]*biz.SchedulingPod, error) {
	return r.pods, nil
}

func (r *schedulingTestRepository) GetSchedulingPod(context.Context, string, string, string) (*biz.SchedulingDetail, error) {
	return &biz.SchedulingDetail{Pod: r.pods[0], Events: biz.SchedulingEvents{Status: "forbidden", Incomplete: true}}, nil
}

func TestSchedulingDetailKeepsPodEvidenceWhenEventsDenied(t *testing.T) {
	repo := &schedulingTestRepository{pods: []*biz.SchedulingPod{{Name: "p", UID: "u", Stage: "waiting", ReasonCodes: []string{"CardInsufficientCore"},
		Condition: &biz.SchedulingCondition{Message: "CardInsufficientCore", TransitionAt: time.Unix(10, 0)},
		Requests:  []biz.SchedulingContainerRequest{{Container: "init", ContainerKind: "init", Resources: []biz.SchedulingResource{{Name: "custom.io/card", Value: "2", Kind: "raw"}}}},
	}}}
	svc := NewSchedulingService(biz.NewSchedulingUsecase(repo))
	reply, err := svc.GetSchedulingPod(context.Background(), &pb.GetSchedulingPodRequest{Namespace: "dev", Name: "p", Uid: "u"})
	if err != nil || reply.Pod.ReasonCodes[0] != "CardInsufficientCore" || reply.EventStatus != "forbidden" || !reply.EventsIncomplete {
		t.Fatalf("denied events erased Pod evidence: %#v, %v", reply, err)
	}
	if reply.EventsFetchedAt != "" || reply.Pod.CreatedAt != "" || reply.Pod.Requests[0].Resources[0].Unit != "" {
		t.Fatalf("unknown values were fabricated: %#v", reply)
	}
}

func TestSchedulingResponsePreservesAscendTemplateAndUnknownCompute(t *testing.T) {
	share := int32(25)
	resources := []biz.SchedulingResource{
		{Name: "example.com/npu", Value: "1", Kind: "count"},
		{Name: "example.com/npu-memory", Value: "8192", Unit: "MiB", Kind: "memory", AscendTemplate: &biz.SchedulingAscendTemplate{Name: "small", AICorePercent: &share}},
		{Name: "example.com/other-memory", Value: "4096", Unit: "MiB", Kind: "memory", AscendTemplate: &biz.SchedulingAscendTemplate{Name: "other"}},
	}
	repo := &schedulingTestRepository{pods: []*biz.SchedulingPod{{Name: "p", UID: "u", Requests: []biz.SchedulingContainerRequest{{Container: "main", Resources: resources}}}}}
	svc := NewSchedulingService(biz.NewSchedulingUsecase(repo))
	reply, err := svc.GetSchedulingPod(context.Background(), &pb.GetSchedulingPodRequest{Namespace: "dev", Name: "p", Uid: "u"})
	if err != nil {
		t.Fatal(err)
	}
	got := reply.Pod.Requests[0].Resources
	if got[0].AscendTemplate != nil || got[1].GetAscendTemplate().GetName() != "small" || got[1].GetAscendTemplate().GetAiCorePercent() != share {
		t.Fatalf("unexpected template data: %v", got)
	}
	if template := got[2].GetAscendTemplate(); template == nil || template.GetName() != "other" || template.AiCorePercent != nil {
		t.Fatalf("unknown compute share was not preserved: %v", template)
	}

	for i, entry := range got {
		encoded, err := kratosjson.MarshalOptions.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		var fields struct {
			AscendTemplate json.RawMessage `json:"ascendTemplate"`
		}
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		want := []string{"", `{"name":"small","aiCorePercent":25}`, `{"name":"other"}`}[i]
		var compact bytes.Buffer
		if len(fields.AscendTemplate) != 0 {
			if err := json.Compact(&compact, fields.AscendTemplate); err != nil {
				t.Fatal(err)
			}
		}
		if compact.String() != want {
			t.Fatalf("resource %d ascendTemplate = %s, want %s", i, compact.String(), want)
		}
	}
}
