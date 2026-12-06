package v1

import (
	"testing"

	openapiv2 "github.com/grpc-ecosystem/grpc-gateway/v2/protoc-gen-openapiv2/options"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

func TestPublicOperationSummaries(t *testing.T) {
	want := map[protoreflect.FullName]string{
		"api.v1.Resources.ListNodes":            "List nodes",
		"api.v1.Resources.GetNode":              "Get node details",
		"api.v1.Resources.ListNodeContainers":   "List node containers",
		"api.v1.Resources.ListDevices":          "List accelerators",
		"api.v1.Resources.GetDevice":            "Get accelerator details",
		"api.v1.Resources.ListContainers":       "List containers",
		"api.v1.Resources.GetContainerRankings": "Get container allocation rankings",
		"api.v1.Resources.GetContainer":         "Get container details",
		"api.v1.Resources.GetSchedulingPod":     "Get pod scheduling diagnostics",
		"api.v1.Resources.GetDeviceConfig":      "Read the HAMi device configuration WebUI uses",
		"api.v1.Resources.GetAbout":             "Read the WebUI build and the versions of the components it depends on",
		"api.v1.Resources.ListWorkloadGroups":   "List workload groups",
		"api.v1.Resources.GetWorkloadGroup":     "Get workload group details",
	}

	dtoOnlyFiles := []protoreflect.FileDescriptor{
		File_api_v1_about_proto,
		File_api_v1_card_proto,
		File_api_v1_container_proto,
		File_api_v1_device_config_proto,
		File_api_v1_monitor_proto,
		File_api_v1_node_proto,
		File_api_v1_scheduling_proto,
		File_api_v1_workload_proto,
	}
	for _, file := range dtoOnlyFiles {
		if got := file.Services().Len(); got != 0 {
			t.Errorf("%s defines %d service(s), want 0 legacy services", file.Path(), got)
		}
	}

	services := File_api_v1_resources_proto.Services()
	for serviceIndex := 0; serviceIndex < services.Len(); serviceIndex++ {
		methods := services.Get(serviceIndex).Methods()
		for methodIndex := 0; methodIndex < methods.Len(); methodIndex++ {
			method := methods.Get(methodIndex)
			wantSummary, ok := want[method.FullName()]
			if !ok {
				t.Errorf("unexpected method %s without checked summary", method.FullName())
				continue
			}
			if got := openAPISummary(t, method); got != wantSummary {
				t.Errorf("%s summary = %q, want %q", method.FullName(), got, wantSummary)
			}
			delete(want, method.FullName())
		}
	}

	for method, summary := range want {
		t.Errorf("operation %s with summary %q was not generated", method, summary)
	}
}

func openAPISummary(t *testing.T, method protoreflect.MethodDescriptor) string {
	t.Helper()
	options, ok := method.Options().(*descriptorpb.MethodOptions)
	if !ok || !proto.HasExtension(options, openapiv2.E_Openapiv2Operation) {
		t.Fatalf("%s has no OpenAPI operation metadata", method.FullName())
	}
	operation, ok := proto.GetExtension(options, openapiv2.E_Openapiv2Operation).(*openapiv2.Operation)
	if !ok {
		t.Fatalf("%s has invalid OpenAPI operation metadata", method.FullName())
	}
	return operation.GetSummary()
}
