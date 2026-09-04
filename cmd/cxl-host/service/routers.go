// Copyright (c) 2024-2026 Seagate Technology LLC and/or its Affiliates

package cxl_host

import (
	openapi "cfm/pkg/redfishapi"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gorilla/mux"
	"k8s.io/klog/v2"
)

// NewCxlHostRouter creates a new router for any number of api routers
func NewCxlHostRouter(ctx context.Context, routers ...openapi.Router) *mux.Router {
	router := mux.NewRouter().StrictSlash(true)
	for _, api := range routers {
		for name, route := range api.Routes() {
			var handler http.Handler
			handler = route.HandlerFunc
			handler = ApiValidateAndLog(ctx, handler, name)

			router.
				Methods(route.Method).
				Path(route.Pattern).
				Name(name).
				Handler(handler)
		}
	}

	return router
}

// OverrideAPIController binds http requests to an api service and writes the service results to the http response
type OverrideAPIController struct {
	service      openapi.DefaultAPIServicer
	errorHandler openapi.ErrorHandler
}

// NewDefaultAPIController creates a override api controller
func NewOverrideAPIController(s openapi.DefaultAPIServicer) openapi.Router {
	controller := &OverrideAPIController{
		service:      s,
		errorHandler: safeErrorHandler,
	}

	return controller
}

// safeErrorHandler is a nil-safe replacement for openapi.DefaultErrorHandler.
// The generated DefaultErrorHandler dereferences result.Code without guarding
// against nil, which panics when a handler passes a nil result. This handler
// falls back to HTTP 500 when result is nil.
func safeErrorHandler(w http.ResponseWriter, r *http.Request, err error, result *openapi.ImplResponse) {
	if _, ok := err.(*openapi.ParsingError); ok {
		code := http.StatusBadRequest
		openapi.EncodeJSONResponse(err.Error(), &code, w)
		return
	}
	if _, ok := err.(*openapi.RequiredError); ok {
		code := http.StatusUnprocessableEntity
		openapi.EncodeJSONResponse(err.Error(), &code, w)
		return
	}
	code := http.StatusInternalServerError
	if result != nil {
		code = result.Code
	}
	klog.ErrorS(err, "cxl-host request failed", "method", r.Method, "uri", r.RequestURI, "code", code)
	openapi.EncodeJSONResponse(err.Error(), &code, w)
}

// Routes returns all the api routes for the DefaultAPIController
func (c *OverrideAPIController) Routes() openapi.Routes {
	return openapi.Routes{
		"RedfishV1SessionServiceSessionsPost": openapi.Route{
			Method:      strings.ToUpper("Post"),
			Pattern:     "/redfish/v1/SessionService/Sessions",
			HandlerFunc: c.RedfishV1SessionServiceSessionsPost,
		},
		"RedfishV1ChassisChassisIdMemoryDomainsMemoryDomainIdMemoryChunksMemoryChunksIdActionsCxlHostMaterializeDaxPost": openapi.Route{
			Method:      strings.ToUpper("Post"),
			Pattern:     "/redfish/v1/Chassis/{chassisId}/MemoryDomains/{memoryDomainId}/MemoryChunks/{memoryChunksId}/Actions/CxlHost.MaterializeDAX",
			HandlerFunc: c.RedfishV1ChassisChassisIdMemoryDomainsMemoryDomainIdMemoryChunksMemoryChunksIdActionsCxlHostMaterializeDaxPost,
		},
		"RedfishV1ChassisChassisIdMemoryDomainsMemoryDomainIdMemoryChunksMemoryChunksIdActionsCxlHostUnmaterializeDaxPost": openapi.Route{
			Method:      strings.ToUpper("Post"),
			Pattern:     "/redfish/v1/Chassis/{chassisId}/MemoryDomains/{memoryDomainId}/MemoryChunks/{memoryChunksId}/Actions/CxlHost.UnmaterializeDAX",
			HandlerFunc: c.RedfishV1ChassisChassisIdMemoryDomainsMemoryDomainIdMemoryChunksMemoryChunksIdActionsCxlHostUnmaterializeDaxPost,
		},
	}
}

// RedfishV1SessionServiceSessionsPost -
func (c *OverrideAPIController) RedfishV1SessionServiceSessionsPost(w http.ResponseWriter, r *http.Request) {
	sessionV171SessionParam := openapi.SessionV171Session{}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(&sessionV171SessionParam); err != nil {
		c.errorHandler(w, r, &openapi.ParsingError{Err: err}, nil)
		return
	}
	// if err := AssertSessionV171SessionRequired(sessionV171SessionParam); err != nil {
	// 	c.errorHandler(w, r, err, nil)
	// 	return
	// }
	// if err := AssertSessionV171SessionConstraints(sessionV171SessionParam); err != nil {
	// 	c.errorHandler(w, r, err, nil)
	// 	return
	// }
	result, err := c.service.RedfishV1SessionServiceSessionsPost(r.Context(), sessionV171SessionParam)
	// If an error occurred, encode the error with the status code
	if err != nil {
		c.errorHandler(w, r, err, &result)
		return
	}

	// Store the token in the HTTP header
	resource, ok := result.Body.(openapi.SessionV171Session)
	if ok {
		w.Header().Set("X-Auth-Token", *resource.Password)
		w.Header().Set("Location", resource.OdataId)
	}

	// If no error, encode the body and the result code
	openapi.EncodeJSONResponse(result.Body, &result.Code, w)
}

// RedfishV1ChassisChassisIdMemoryDomainsMemoryDomainIdMemoryChunksMemoryChunksIdActionsCxlHostMaterializeDaxPost -
// Handles the MaterializeDAX Redfish action.
func (c *OverrideAPIController) RedfishV1ChassisChassisIdMemoryDomainsMemoryDomainIdMemoryChunksMemoryChunksIdActionsCxlHostMaterializeDaxPost(w http.ResponseWriter, r *http.Request) {
	req := MaterializeDAXRequest{}
	d := json.NewDecoder(r.Body)
	if err := d.Decode(&req); err != nil {
		c.errorHandler(w, r, &openapi.ParsingError{Err: err}, nil)
		return
	}

	// Resolve CxlBdf from the memoryChunksId URL path parameter.
	vars := mux.Vars(r)
	if chunkId, ok := vars["memoryChunksId"]; ok {
		req.CxlBdf = BDtoBDF(chunkId)
	}

	// Resolve DaxRegion from the BDF→region mapping discovered at startup.
	if req.CxlBdf != "" && req.DaxRegion == "" {
		if region := GetDaxRegionForBDF(req.CxlBdf); region != "" {
			req.DaxRegion = region
		}
	}

	lifecycle := GetDaxLifecycle()
	if lifecycle == nil {
		c.errorHandler(w, r, fmt.Errorf("DAX lifecycle not initialized"), nil)
		return
	}

	if err := lifecycle.Materialize(req); err != nil {
		c.errorHandler(w, r, err, nil)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// RedfishV1ChassisChassisIdMemoryDomainsMemoryDomainIdMemoryChunksMemoryChunksIdActionsCxlHostUnmaterializeDaxPost -
// Handles the UnmaterializeDAX Redfish action.
func (c *OverrideAPIController) RedfishV1ChassisChassisIdMemoryDomainsMemoryDomainIdMemoryChunksMemoryChunksIdActionsCxlHostUnmaterializeDaxPost(w http.ResponseWriter, r *http.Request) {
	req := UnmaterializeDAXRequest{}
	d := json.NewDecoder(r.Body)
	if err := d.Decode(&req); err != nil {
		c.errorHandler(w, r, &openapi.ParsingError{Err: err}, nil)
		return
	}

	lifecycle := GetDaxLifecycle()
	if lifecycle == nil {
		c.errorHandler(w, r, fmt.Errorf("DAX lifecycle not initialized"), nil)
		return
	}

	if err := lifecycle.Unmaterialize(req.AllocationID); err != nil {
		c.errorHandler(w, r, err, nil)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}
