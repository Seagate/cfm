// Copyright (c) 2024-2026 Seagate Technology LLC and/or its Affiliates

package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/rs/cors"
	"k8s.io/klog/v2"

	"cfm/pkg/api"
	"cfm/pkg/common"
	"cfm/pkg/common/datastore"
	"cfm/pkg/openapi"
	"cfm/pkg/redfishapi"
	"cfm/pkg/security"
	"cfm/services"
)

var Version = "1.x.x"

// This variable is filled in during the linker step - -ldflags "-X main.buildTime=`date -u '+%Y-%m-%dT%H:%M:%S'`"
var buildTime = ""

func main() {

	var err error
	var wg sync.WaitGroup

	// Extract settings and initialize context using command line args, env, config file, or defaults
	settings := common.Settings{}
	ctx := context.Background()
	ctx, err = settings.InitContext(os.Args, ctx)
	if err != nil {
		fmt.Printf("ERROR: parsing parameters, err=%v\n", err)
		os.Exit(1)
	}

	// Use contextual logging by pulling the logger from the context, and structured logging using Info or Error
	klog.EnableContextualLogging(true)

	// Set verbosity level according to the 'verbosity' flag
	var l klog.Level
	l.Set(settings.Verbosity)
	logger := klog.FromContext(ctx)

	// cfm-service banner
	logger.Info("[] cfm-service", "version", Version, "build", buildTime)
	args := strings.Join(os.Args[1:], " ")
	logger.V(0).Info("cfm-service", "args", args)
	logger.V(0).Info("cfm-service", "settings", settings)

	if settings.Version {
		os.Exit(0)
	}

	// Create a new router passing in context, which is passed on to every http request
	defaultApiService := api.NewCfmApiService(Version)
	defaultApiController := openapi.NewDefaultAPIController(defaultApiService)
	router := api.NewCfmRouter(ctx, defaultApiController)

	defaultRedfishService := api.NewRedfishApiService(Version)
	defaultRedfishController := redfishapi.NewDefaultAPIController(defaultRedfishService)
	api.AddRedfishRouter(ctx, router, defaultRedfishController)

	// Load datastore
	datastore.DStore().Restore()
	data := datastore.DStore().GetDataStore()

	// Check if there are any devices in the data store
	bladeExist := len(data.ApplianceData) != 0
	hostExist := len(data.HostData) != 0

	// If there are no devices in the data store, do discovery, otherwise skip
	if !bladeExist && !hostExist {
		// Discover devices before loading datastore
		bladeDevices, errBlade := services.DiscoverDevices(ctx, defaultApiService, "blade")
		hostDevices, errHost := services.DiscoverDevices(ctx, defaultApiService, "cxl-host")
		// Add the discovered devices into datastore
		if errBlade == nil && errHost == nil {
			services.AddDiscoveredDevices(ctx, defaultApiService, bladeDevices, hostDevices)
		}
		// Update data
		data = datastore.DStore().GetDataStore()
	}

	datastore.ReloadDataStore(ctx, defaultApiService, data)

	// Set up CORS middleware (for webui)
	c := cors.AllowAll()
	handler := c.Handler(router)

	// Generate the cfm-service with the self-signed certificate
	server, err := GenerateCfmServer(ctx, &settings, &handler)
	if err != nil {
		logger.Error(err, ", failed to generate cfm server: %s", err)
		os.Exit(1)
	}

	// Attempt to start cfm-service's webui service on a separate thread
	if settings.Webui {
		webuiDistPath, err := services.FindWebUIDistPath(ctx)
		if err != nil {
			logger.Error(err, ", [WEBUI] unable to locate cfm-service's webui service distro")
		} else {
			wg.Add(1)
			go services.StartWebUIService(ctx, &settings.WebuiPort, &settings.Port, webuiDistPath)
		}
	}

	// Start the main service
	logger.V(0).Info("cfm-service web server", "port", settings.Port)
	log.Fatal(server.ListenAndServeTLS("", ""))
}

// GenerateCfmServer - Generates the primary cfm server using a runtine-generated self-signed certificate.
// Updates environmenetal variable SEAGATE_CFM_SERVICE_CRT_PATH.
// Saves the certificate to the SEAGATE_CFM_SERVICE_CRT_PATH location so that it can be shared with a local client.
func GenerateCfmServer(ctx context.Context, settings *common.Settings, handler *http.Handler) (*http.Server, error) {
	logger := klog.FromContext(ctx)

	// Set environment variable (visible to webui but not cli (runs in different shell))
	err := os.Setenv("SEAGATE_CFM_SERVICE_CRT_PATH", security.SEAGATE_CFM_SERVICE_CRT_FILEPATH)
	if err != nil {
		return nil, fmt.Errorf("failure: setting environment variable: %v", err)
	}

	var cert *tls.Certificate
	var certPEM, keyPEM []byte

	_, errService := os.Stat(security.SEAGATE_CFM_SERVICE_CRT_FILEPATH)
	_, errWebui := os.Stat(security.SEAGATE_CFM_CRT_FILEPATH)
	_, errKey := os.Stat(security.SEAGATE_CFM_KEY_FILEPATH)
	allExist := !os.IsNotExist(errService) && !os.IsNotExist(errWebui) && !os.IsNotExist(errKey)

	if allExist {
		logger.V(2).Info("cfm tls cert/key already exist, loading existing cert")
		certPEM, err = os.ReadFile(security.SEAGATE_CFM_CRT_FILEPATH)
		if err != nil {
			return nil, fmt.Errorf("failure: reading existing tls cert file: %v", err)
		}
		keyPEM, err = os.ReadFile(security.SEAGATE_CFM_KEY_FILEPATH)
		if err != nil {
			return nil, fmt.Errorf("failure: reading existing tls key file: %v", err)
		}
		tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return nil, fmt.Errorf("failure: loading tls cert/key pair: %v", err)
		}
		cert = &tlsCert
	} else {
		cert, certPEM, keyPEM, err = security.GenerateSelfSignedCert()
		if err != nil {
			return nil, fmt.Errorf("failure: tls (self-signed) certificate generation: %v", err)
		}

		err = os.WriteFile(security.SEAGATE_CFM_SERVICE_CRT_FILEPATH, []byte(certPEM), 0644)
		if err != nil {
			return nil, fmt.Errorf("failure: tls cert file save: %v", err)
		}
		logger.V(2).Info(fmt.Sprintf("cfm tls (self-signed) cert file saved to: %s ", security.SEAGATE_CFM_SERVICE_CRT_FILEPATH))

		err = os.MkdirAll("/etc/certs", 0700)
		if err != nil {
			return nil, fmt.Errorf("failure: creating directory: %v", err)
		}
		err = os.WriteFile(security.SEAGATE_CFM_CRT_FILEPATH, []byte(certPEM), 0644)
		if err != nil {
			return nil, fmt.Errorf("failure: cert file save for webui: %v", err)
		}
		err = os.WriteFile(security.SEAGATE_CFM_KEY_FILEPATH, []byte(keyPEM), 0644)
		if err != nil {
			return nil, fmt.Errorf("failure: key file save for webui: %v", err)
		}

		cmd := exec.Command("update-ca-certificates")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("failure: update CA certificates: %v", err)
		}
	}

	logger.V(2).Info(fmt.Sprintf("settings Webui: %t ", settings.Webui))

	server := &http.Server{
		Addr: ":" + settings.Port,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{*cert},
		},
		Handler: *handler,
	}

	return server, nil
}
