package mongodb

import (
	"context"
	"strings"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func preparationSelectors(p environment.Profile) map[string]environment.Selector {
	selectors := map[string]environment.Selector{}
	definition := p.TargetDefinition()
	for _, tool := range definition.Tools {
		selectors["tools:"+tool.ID] = tool.Selector
	}
	for _, service := range definition.Services {
		selectors["services:"+service.ID] = service.Selector
	}
	if browser := definition.Browser; browser != nil {
		selectors["browser:"+browser.ID] = browser.Selector
	}
	return selectors
}

func preparationCatalogKey(config tools.ServiceConfig, selector string) tools.ComponentCatalogKey {
	kind, id, _ := strings.Cut(selector, ":")
	return config.ComponentKey(kind, id)
}

func (s *Store) preparationCatalogs(ctx context.Context, ids map[string]bool) (map[string]tools.ComponentCatalog, error) {
	keys := bson.A{}
	for key := range ids {
		keys = append(keys, key)
	}
	cursor, err := s.database.Collection(ToolCatalogsCollection).Find(ctx, bson.M{"_id": bson.M{"$in": keys}})
	if err != nil {
		return nil, err
	}
	var records []tools.ComponentCatalog
	if err := cursor.All(ctx, &records); err != nil {
		return nil, err
	}
	result := map[string]tools.ComponentCatalog{}
	for _, record := range records {
		result[record.ID] = record
	}
	return result, nil
}
