package registry

import (
	"context"
	"log"
	"time"

	v1 "github.com/pbufio/pbuf-registry/gen/pbuf-registry/v1"
	"github.com/pbufio/pbuf-registry/internal/cli/model"
	"github.com/pbufio/pbuf-registry/internal/cli/patcher"
)

const timeout = 60 * time.Second

// PullModuleFiles downloads the .proto files of a module tag from PBUF registry.
func PullModuleFiles(module *model.Module, client v1.RegistryClient) ([]*v1.ProtoFile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	response, err := client.PullModule(ctx, &v1.PullModuleRequest{
		Name: module.Name,
		Tag:  module.Tag,
	})
	if err != nil {
		return nil, err
	}
	return response.Protofiles, nil
}

// VendorRegistryModule vendors proto files of a module from PBUF registry and returns the written paths.
func VendorRegistryModule(module *model.Module, client v1.RegistryClient, patchers []patcher.Patcher) ([]string, error) {
	log.Printf("start vendoring .proto files. module name: %s, path: %s", module.Name, module.Path)

	outputRoot, err := patcher.NormalizeRelativeDir(module.OutputFolder)
	if err != nil {
		return nil, err
	}
	moduleSubpath, err := patcher.NormalizeModuleSubpath(module.Path)
	if err != nil {
		return nil, err
	}

	protoFiles, err := PullModuleFiles(module, client)
	if err != nil {
		log.Printf("failed to pull module: %v", err)
		return nil, err
	}

	var written []string
	for _, protoFile := range protoFiles {
		targetPath, include := patcher.MapVendoredProtoPath(protoFile.Filename, moduleSubpath, outputRoot)
		if !include {
			continue
		}
		if err := patcher.WriteVendoredProto(targetPath, outputRoot, module.GenerateOutputFolder, protoFile.Content, patchers); err != nil {
			return nil, err
		}
		written = append(written, targetPath)
	}

	log.Printf("successfully vendoring .proto files. module name: %s, path: %s", module.Name, module.Path)

	return written, nil
}
