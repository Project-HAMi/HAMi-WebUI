package service

import (
	"context"
	"time"
	pb "vgpu/api/v1"
	"vgpu/internal/data/prom"

	"github.com/go-kratos/kratos/v2/errors"
	"github.com/jinzhu/copier"
	"github.com/prometheus/common/model"
)

type MonitorService struct {
	promClient *prom.Client
}

func NewMonitorService(promClient *prom.Client) *MonitorService {
	return &MonitorService{promClient: promClient}
}

func (s *MonitorService) QueryInstant(ctx context.Context, req *pb.QueryInstantRequest) (*pb.InstantResponse, error) {
	at := time.Now()
	if requested := req.GetTime(); requested != "" {
		parsed, err := time.Parse(time.RFC3339Nano, requested)
		if err != nil {
			return nil, errors.BadRequest("INVALID_ARGUMENT", "time must be an RFC3339 timestamp")
		}
		at = parsed
	}
	value, err := s.promClient.QueryAt(ctx, req.GetQuery(), at)
	if err != nil {
		return nil, pb.ErrorVgpuDomainError("%s", err)
	}
	vectorValue, ok := value.(model.Vector)
	if !ok {
		return nil, pb.ErrorTransformError("Error casting result to model.Vector")
	}
	var res = &pb.InstantResponse{}
	copier.Copy(&res.Data, &vectorValue)
	return res, nil
}
