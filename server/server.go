package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/httplog/v3"
	"github.com/mhyllander/rpi_plug_controller/db"
	"github.com/mhyllander/rpi_plug_controller/web"
)

const (
	listenAddress   = ":3333"
	requestTimeout  = 30 * time.Second
	shutdownTimeout = 10 * time.Second
)

// Notifier is told about changes that require plugs to be evaluated.
type Notifier interface {
	SensorUpdated(ctx context.Context, sensorId string)
	PlugChanged(ctx context.Context, plugId string)
}

type Server struct {
	store        *db.Store
	notifier     Notifier
	rootTemplate *template.Template
}

type WebSensor struct {
	SensorId  string
	IpAddress string
	PlugId    string
	State     string
	Value     string
	Min       string
	Max       string
	MinInput  string // full precision, for the threshold form
	MaxInput  string
	UpdatedAt string
}

type WebPlugSensor struct {
	SensorId string
	State    string
}

type WebPlug struct {
	PlugId    string
	IpAddress string
	Sensors   []WebPlugSensor
	State     string
	Response  string
	UpdatedAt string
}

type RootData struct {
	PageTitle string
	Sensors   []WebSensor
	SensorIds []string
	Plugs     []WebPlug
}

func NoBreak(s string) template.HTML {
	for _, ch := range []string{":", "-", ".", ","} {
		s = strings.ReplaceAll(s, ch, ch+"&NoBreak;")
	}
	return template.HTML(s)
}

func New(store *db.Store, notifier Notifier) *Server {
	webFunctions := template.FuncMap{
		"NoBreak": NoBreak,
	}
	return &Server{
		store:        store,
		notifier:     notifier,
		rootTemplate: template.Must(template.New("root.gohtml").Funcs(webFunctions).Parse(web.RootTemplate)),
	}
}

// Parses a finite floating point number.
func parseFiniteFloat32(s string) (float32, error) {
	value, err := strconv.ParseFloat(s, 32)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, errors.New("not a finite number")
	}
	return float32(value), nil
}

func (s *Server) getRoot(w http.ResponseWriter, r *http.Request) {
	sensors, err := s.store.GetAllSensors()
	if err != nil {
		slog.Error("failed to get all sensors", "err", err)
		http.Error(w, "failed to get sensors", http.StatusInternalServerError)
		return
	}
	webSensors := make([]WebSensor, 0, len(sensors))
	sensorIds := make([]string, 0, len(sensors))
	sensorsByPlugId := make(map[string][]WebPlugSensor)
	for _, sensor := range sensors {
		// sensors are ordered by sensorId, so duplicates are adjacent
		if len(sensorIds) == 0 || sensorIds[len(sensorIds)-1] != sensor.SensorId {
			sensorIds = append(sensorIds, sensor.SensorId)
		}
		sensorsByPlugId[sensor.PlugId] = append(sensorsByPlugId[sensor.PlugId], WebPlugSensor{
			SensorId: sensor.SensorId,
			State:    sensor.State,
		})

		webSensors = append(webSensors, WebSensor{
			SensorId:  sensor.SensorId,
			IpAddress: sensor.IpAddress,
			PlugId:    sensor.PlugId,
			State:     sensor.State,
			Value:     fmt.Sprintf("%0.1f", sensor.Value),
			Min:       fmt.Sprintf("%0.1f", sensor.Min),
			Max:       fmt.Sprintf("%0.1f", sensor.Max),
			MinInput:  strconv.FormatFloat(float64(sensor.Min), 'f', -1, 32),
			MaxInput:  strconv.FormatFloat(float64(sensor.Max), 'f', -1, 32),
			UpdatedAt: sensor.UpdatedAt.Format(time.DateTime),
		})
	}

	plugs, err := s.store.GetAllPlugs()
	if err != nil {
		slog.Error("failed to get all plugs", "err", err)
		http.Error(w, "failed to get plugs", http.StatusInternalServerError)
		return
	}
	webPlugs := make([]WebPlug, 0, len(plugs))
	for _, plug := range plugs {
		webPlugs = append(webPlugs, WebPlug{
			PlugId:    plug.PlugId,
			IpAddress: plug.IpAddress,
			Sensors:   sensorsByPlugId[plug.PlugId],
			State:     plug.State,
			Response:  plug.Response,
			UpdatedAt: plug.UpdatedAt.Format(time.DateTime),
		})
	}

	data := RootData{
		PageTitle: "Plugs Controller",
		Sensors:   webSensors,
		SensorIds: sensorIds,
		Plugs:     webPlugs,
	}

	// render to a buffer, so that a failure can still be reported as an error
	var page bytes.Buffer
	if err := s.rootTemplate.Execute(&page, data); err != nil {
		slog.Error("failed to render root page", "err", err)
		http.Error(w, "failed to render page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(page.Bytes())
}

// Responds to a form submission. Client errors are reported with their
// message, and success redirects back to the status page.
func respondToForm(w http.ResponseWriter, r *http.Request, status int, message string) {
	switch {
	case message != "":
		http.Error(w, message, status)
	case status >= http.StatusBadRequest:
		w.WriteHeader(status)
	default:
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

// Parses and validates a pair of thresholds. Returns an error message if they
// are invalid.
func parseThresholds(minParam, maxParam string) (float32, float32, string) {
	minValue, err := parseFiniteFloat32(minParam)
	if err != nil {
		slog.Error("failed to convert to float", "min", minParam, "err", err)
		return 0, 0, "min must be a number"
	}
	maxValue, err := parseFiniteFloat32(maxParam)
	if err != nil {
		slog.Error("failed to convert to float", "max", maxParam, "err", err)
		return 0, 0, "max must be a number"
	}
	if minValue > maxValue {
		return 0, 0, "min must not be greater than max"
	}
	return minValue, maxValue, ""
}

// Validates and stores the thresholds of a sensor/plug pair, and notifies the
// controller so that the new thresholds take effect immediately.
// Returns the HTTP status code to respond with, and an error message for
// client errors.
func (s *Server) setThresholds(ctx context.Context, sensorId, plugId, minParam, maxParam string) (int, string) {
	slog.Info("update sensor plug", "sensorId", sensorId, "plugId", plugId, "min", minParam, "max", maxParam)

	minValue, maxValue, message := parseThresholds(minParam, maxParam)
	if message != "" {
		return http.StatusBadRequest, message
	}

	if err := s.store.UpsertSensorPlug(sensorId, plugId, minValue, maxValue); err != nil {
		slog.Error("failed to update sensor plug", "sensorId", sensorId, "plugId", plugId, "err", err)
		return http.StatusInternalServerError, ""
	}

	s.notifier.SensorUpdated(ctx, sensorId)

	return http.StatusNoContent, ""
}

func (s *Server) handleUpdateSensorPlug(w http.ResponseWriter, r *http.Request) {
	status, message := s.setThresholds(
		r.Context(),
		chi.URLParam(r, "sensorId"),
		chi.URLParam(r, "plugId"),
		chi.URLParam(r, "min"),
		chi.URLParam(r, "max"),
	)
	if message != "" {
		http.Error(w, message, status)
		return
	}
	w.WriteHeader(status)
}

// Handles the sensors table form, which holds the thresholds of all
// sensor/plug links. All rows are validated before any of them are stored.
func (s *Server) handleUpdateThresholdsForm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}

	sensorIds := r.PostForm["sensorId"]
	plugIds := r.PostForm["plugId"]
	minParams := r.PostForm["min"]
	maxParams := r.PostForm["max"]
	rowCount := len(sensorIds)
	if len(plugIds) != rowCount || len(minParams) != rowCount || len(maxParams) != rowCount {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}

	updates := make([]db.ThresholdUpdate, 0, rowCount)
	for i := range rowCount {
		minValue, maxValue, message := parseThresholds(minParams[i], maxParams[i])
		if message != "" {
			http.Error(w, fmt.Sprintf("sensor %s, plug %s: %s", sensorIds[i], plugIds[i], message), http.StatusBadRequest)
			return
		}
		updates = append(updates, db.ThresholdUpdate{
			SensorId: sensorIds[i],
			PlugId:   plugIds[i],
			Min:      minValue,
			Max:      maxValue,
		})
	}

	changedSensorIds, err := s.store.UpdateThresholds(updates)
	if err != nil {
		slog.Error("failed to update thresholds", "err", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	slog.Info("updated thresholds", "sensorIds", changedSensorIds)

	notifiedSensorIds := make(map[string]bool, len(changedSensorIds))
	for _, sensorId := range changedSensorIds {
		if !notifiedSensorIds[sensorId] {
			notifiedSensorIds[sensorId] = true
			s.notifier.SensorUpdated(r.Context(), sensorId)
		}
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// Handles the form that links a sensor to an existing plug.
func (s *Server) handleAddSensorForm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}

	sensorId := strings.TrimSpace(r.PostForm.Get("sensorId"))
	plugId := r.PostForm.Get("plugId")
	if sensorId == "" {
		http.Error(w, "sensor must not be empty", http.StatusBadRequest)
		return
	}
	plugExists, err := s.store.PlugExists(plugId)
	if err != nil {
		slog.Error("failed to get plug", "plugId", plugId, "err", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if !plugExists {
		http.Error(w, "unknown plug", http.StatusBadRequest)
		return
	}

	status, message := s.setThresholds(r.Context(), sensorId, plugId, r.PostForm.Get("min"), r.PostForm.Get("max"))
	respondToForm(w, r, status, message)
}

// Handles the delete button of a row in the sensors table.
func (s *Server) handleDeleteSensorForm(w http.ResponseWriter, r *http.Request) {
	sensorId := chi.URLParam(r, "sensorId")
	plugId := chi.URLParam(r, "plugId")
	if err := s.deleteSensor(r.Context(), sensorId, plugId); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleUpdateSensorValue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ipAddress := middleware.GetClientIP(ctx)
	sensorId := chi.URLParam(r, "sensorId")
	value := chi.URLParam(r, "value")
	slog.Info("update sensor value", "sensorId", sensorId, "ipAddress", ipAddress, "value", value)

	valueF, err := parseFiniteFloat32(value)
	if err != nil {
		slog.Error("failed to convert to float", "value", value, "err", err)
		http.Error(w, "value must be a number", http.StatusBadRequest)
		return
	}

	if err := s.store.UpdateSensorValue(sensorId, ipAddress, valueF); err != nil {
		slog.Error("failed to update sensor value", "err", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	s.notifier.SensorUpdated(ctx, sensorId)

	w.WriteHeader(http.StatusNoContent)
}

// Deletes the link between a sensor and a plug, or all links of the sensor if
// plugId is empty, and notifies the controller about the affected plugs.
func (s *Server) deleteSensor(ctx context.Context, sensorId, plugId string) error {
	slog.Info("delete sensor", "sensorId", sensorId, "plugId", plugId)

	// Collect the plugIds that are affected by deleting the sensor.
	// If no specific plugId has been provided, we will be updating all
	// related plugs, and must get them before deleting the sensor.
	plugIds := make([]string, 0, 10)
	if plugId != "" {
		plugIds = append(plugIds, plugId)
	} else {
		sensors, err := s.store.GetSensorsById(sensorId)
		if err != nil {
			slog.Error("failed to get plugs for sensor", "sensorId", sensorId, "err", err)
			return err
		}
		for _, sensor := range sensors {
			plugIds = append(plugIds, sensor.PlugId)
		}
	}

	if err := s.store.DeleteSensor(sensorId, plugId); err != nil {
		slog.Error("failed to delete sensor", "sensorId", sensorId, "plugId", plugId, "err", err)
		return err
	}

	// the affected plugs must be re-evaluated without the sensor
	for _, affectedPlugId := range plugIds {
		s.notifier.PlugChanged(ctx, affectedPlugId)
	}
	return nil
}

func (s *Server) handleDeleteSensor(w http.ResponseWriter, r *http.Request) {
	sensorId := chi.URLParam(r, "sensorId")
	plugId := chi.URLParam(r, "plugId") // optional, "" if not provided
	if err := s.deleteSensor(r.Context(), sensorId, plugId); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Validates and stores a plug. Returns the HTTP status code to respond with,
// and an error message for client errors.
func (s *Server) upsertPlug(plugId, ipAddress string) (int, string) {
	slog.Info("update plug", "plugId", plugId, "ipAddress", ipAddress)

	if plugId == "" {
		return http.StatusBadRequest, "plug must not be empty"
	}
	if _, err := netip.ParseAddr(ipAddress); err != nil {
		return http.StatusBadRequest, "ipAddress must be an IP address"
	}

	if err := s.store.UpsertPlug(plugId, ipAddress); err != nil {
		slog.Error("failed to update plug", "plugId", plugId, "err", err)
		return http.StatusInternalServerError, ""
	}
	return http.StatusNoContent, ""
}

func (s *Server) handleUpdatePlug(w http.ResponseWriter, r *http.Request) {
	status, message := s.upsertPlug(chi.URLParam(r, "plugId"), chi.URLParam(r, "ipAddress"))
	if message != "" {
		http.Error(w, message, status)
		return
	}
	w.WriteHeader(status)
}

// Handles the form that adds or updates a plug.
func (s *Server) handleAddPlugForm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}

	status, message := s.upsertPlug(
		strings.TrimSpace(r.PostForm.Get("plugId")),
		strings.TrimSpace(r.PostForm.Get("ipAddress")),
	)
	respondToForm(w, r, status, message)
}

func (s *Server) deletePlug(plugId string) error {
	slog.Info("delete plug", "plugId", plugId)

	if err := s.store.DeletePlug(plugId); err != nil {
		slog.Error("failed to delete plug", "plugId", plugId, "err", err)
		return err
	}
	return nil
}

func (s *Server) handleDeletePlug(w http.ResponseWriter, r *http.Request) {
	if err := s.deletePlug(chi.URLParam(r, "plugId")); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Handles the delete button of a row in the plugs table.
func (s *Server) handleDeletePlugForm(w http.ResponseWriter, r *http.Request) {
	if err := s.deletePlug(chi.URLParam(r, "plugId")); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) routes() http.Handler {
	r := chi.NewRouter()

	// A good base middleware stack
	r.Use(middleware.RequestID)
	r.Use(middleware.ClientIPFromRemoteAddr)
	r.Use(httplog.RequestLogger(slog.Default(), &httplog.Options{}))
	r.Use(middleware.Recoverer)

	// Set a timeout value on the request context (ctx), that will signal
	// through ctx.Done() that the request has timed out and further
	// processing should be stopped.
	r.Use(middleware.Timeout(requestTimeout))

	// status page
	r.Get("/", s.getRoot)

	// status page forms
	r.Post("/sensors", s.handleAddSensorForm)
	r.Post("/sensors/thresholds", s.handleUpdateThresholdsForm)
	r.Post("/plugs", s.handleAddPlugForm)

	// Sensor API
	r.Route("/sensor/{sensorId}", func(r chi.Router) {
		r.Get("/plug/{plugId}/min/{min}/max/{max}", s.handleUpdateSensorPlug)
		r.Post("/plug/{plugId}/delete", s.handleDeleteSensorForm)
		r.Get("/value/{value}", s.handleUpdateSensorValue)
		r.Delete("/{plugId}", s.handleDeleteSensor)
		r.Delete("/", s.handleDeleteSensor)
	})

	// Plug API
	r.Route("/plug/{plugId}", func(r chi.Router) {
		r.Get("/ip/{ipAddress}", s.handleUpdatePlug)
		r.Post("/delete", s.handleDeletePlugForm)
		r.Delete("/", s.handleDeletePlug)
	})

	return r
}

// ListenAndServe serves requests until ctx is cancelled, or the server fails.
func (s *Server) ListenAndServe(ctx context.Context) error {
	srv := &http.Server{
		Addr:              listenAddress,
		Handler:           s.routes(),
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelError),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      requestTimeout + 5*time.Second,
		IdleTimeout:       time.Minute,
	}

	serverErr := make(chan error, 1)
	go func() {
		serverErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serverErr:
		return fmt.Errorf("server failed: %w", err)
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("server shutdown: %w", err)
	}
	slog.Info("server closed")
	return nil
}
