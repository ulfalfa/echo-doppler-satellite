package main

import (
	"context"
	"fmt"
	"time"
)

// Entity categories of the ESPHome API.
const (
	categoryNone       = 0
	categoryConfig     = 1
	categoryDiagnostic = 2
)

const sensorStateMeasurement = 1

// entity is something Home Assistant can show or control. Every kind
// (select, switch, number, sensor, button) answers the same four questions,
// so listing, state reports and commands are written once.
type entity interface {
	entityKey() uint32
	// listMessage describes the entity for ListEntitiesRequest.
	listMessage() (msgType int, w *pbWriter, err error)
	// stateMessage reports the current state; msgType 0 means the entity has none.
	stateMessage() (msgType int, w *pbWriter, err error)
	// commandType is the message type that controls the entity.
	commandType() int
	command(m pbMessage) error
}

type entityMeta struct {
	key      uint32
	objectID string
	name     string
	icon     string
	category uint64
}

func (m entityMeta) entityKey() uint32 { return m.key }

func (m entityMeta) writeHeader(w *pbWriter) {
	w.str(1, m.objectID)
	w.fixed32(2, m.key)
	w.str(3, m.name)
	w.str(5, m.icon)
}

type selectEntity struct {
	entityMeta
	options func() ([]string, error)
	get     func() (string, error)
	set     func(string) error
}

func (e selectEntity) listMessage() (int, *pbWriter, error) {
	options, err := e.options()
	if err != nil {
		return 0, nil, err
	}
	var w pbWriter
	e.writeHeader(&w)
	for _, o := range options {
		w.str(6, o)
	}
	w.uvarint(8, e.category)
	return msgListEntitiesSelect, &w, nil
}

func (e selectEntity) stateMessage() (int, *pbWriter, error) {
	state, err := e.get()
	if err != nil {
		return 0, nil, err
	}
	var w pbWriter
	w.fixed32(1, e.key)
	w.str(2, state)
	return msgSelectState, &w, nil
}

func (e selectEntity) commandType() int { return msgSelectCommand }

func (e selectEntity) command(m pbMessage) error {
	option := m.str(2)
	options, err := e.options()
	if err != nil {
		return err
	}
	if !contains(options, option) {
		return fmt.Errorf("unknown option %q", option)
	}
	return e.set(option)
}

type switchEntity struct {
	entityMeta
	get func() bool
	set func(bool) error
}

func (e switchEntity) listMessage() (int, *pbWriter, error) {
	var w pbWriter
	e.writeHeader(&w)
	w.uvarint(8, e.category)
	return msgListEntitiesSwitch, &w, nil
}

func (e switchEntity) stateMessage() (int, *pbWriter, error) {
	var w pbWriter
	w.fixed32(1, e.key)
	w.boolean(2, e.get())
	return msgSwitchState, &w, nil
}

func (e switchEntity) commandType() int { return msgSwitchCommand }

func (e switchEntity) command(m pbMessage) error { return e.set(m.boolean(2)) }

type numberEntity struct {
	entityMeta
	min, max, step float32
	unit           string
	get            func() (float32, error)
	set            func(float32) error
}

func (e numberEntity) listMessage() (int, *pbWriter, error) {
	var w pbWriter
	e.writeHeader(&w)
	w.float32(6, e.min)
	w.float32(7, e.max)
	w.float32(8, e.step)
	w.uvarint(10, e.category)
	w.str(11, e.unit)
	return msgListEntitiesNumber, &w, nil
}

func (e numberEntity) stateMessage() (int, *pbWriter, error) {
	v, err := e.get()
	if err != nil {
		return 0, nil, err
	}
	var w pbWriter
	w.fixed32(1, e.key)
	w.float32(2, v)
	return msgNumberState, &w, nil
}

func (e numberEntity) commandType() int { return msgNumberCommand }

func (e numberEntity) command(m pbMessage) error {
	v := m.float32(2)
	if v < e.min || v > e.max {
		return fmt.Errorf("value %v outside %v..%v", v, e.min, e.max)
	}
	return e.set(v)
}

type sensorEntity struct {
	entityMeta
	unit        string
	deviceClass string
	get         func() (float32, error)
}

func (e sensorEntity) listMessage() (int, *pbWriter, error) {
	var w pbWriter
	e.writeHeader(&w)
	w.str(6, e.unit)
	w.str(9, e.deviceClass)
	w.uvarint(10, sensorStateMeasurement)
	w.uvarint(13, e.category)
	return msgListEntitiesSensor, &w, nil
}

func (e sensorEntity) stateMessage() (int, *pbWriter, error) {
	v, err := e.get()
	if err != nil {
		return 0, nil, err
	}
	var w pbWriter
	w.fixed32(1, e.key)
	w.float32(2, v)
	return msgSensorState, &w, nil
}

func (e sensorEntity) commandType() int { return 0 }

func (e sensorEntity) command(pbMessage) error { return fmt.Errorf("sensor cannot be controlled") }

type buttonEntity struct {
	entityMeta
	deviceClass string
	press       func() error
}

func (e buttonEntity) listMessage() (int, *pbWriter, error) {
	var w pbWriter
	e.writeHeader(&w)
	w.uvarint(7, e.category)
	w.str(8, e.deviceClass)
	return msgListEntitiesButton, &w, nil
}

func (e buttonEntity) stateMessage() (int, *pbWriter, error) { return 0, nil, nil }

func (e buttonEntity) commandType() int { return msgButtonCommand }

func (e buttonEntity) command(pbMessage) error { return e.press() }

// eventEntity reports things that happen (a button press) instead of a state.
type eventEntity struct {
	entityMeta
	deviceClass string
	eventTypes  []string
}

func (e eventEntity) listMessage() (int, *pbWriter, error) {
	var w pbWriter
	e.writeHeader(&w)
	w.uvarint(7, e.category)
	w.str(8, e.deviceClass)
	for _, t := range e.eventTypes {
		w.str(9, t)
	}
	return msgListEntitiesEvent, &w, nil
}

func (e eventEntity) stateMessage() (int, *pbWriter, error) { return 0, nil, nil }

func (e eventEntity) commandType() int { return 0 }

func (e eventEntity) command(pbMessage) error { return fmt.Errorf("event cannot be controlled") }

// fireEvent tells every client that watches states about an event.
func (s *satellite) fireEvent(key uint32, eventType string) {
	var w pbWriter
	w.fixed32(1, key)
	w.str(2, eventType)
	for _, c := range s.watchers() {
		if err := c.send(msgEvent, &w); err != nil {
			s.log.Printf("event %q: report to %s: %v", eventType, c.conn.RemoteAddr(), err)
		}
	}
}

func contains(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}

func (s *satellite) entityByKey(key uint32) entity {
	for _, e := range s.entities {
		if e.entityKey() == key {
			return e
		}
	}
	return nil
}

// listEntities answers ListEntitiesRequest. An entity that cannot describe
// itself is left out: the device stays usable as a voice satellite.
func (c *clientConn) listEntities() error {
	for _, e := range c.sat.entities {
		msgType, w, err := e.listMessage()
		if err != nil {
			c.sat.log.Printf("entity %#x not offered: %v", e.entityKey(), err)
			continue
		}
		if err := c.send(msgType, w); err != nil {
			return err
		}
	}
	return nil
}

// subscribeStates registers the client for state updates and sends all
// current states.
func (c *clientConn) subscribeStates() error {
	c.sat.addWatcher(c)
	for _, e := range c.sat.entities {
		if err := c.sendState(e); err != nil {
			return err
		}
	}
	return nil
}

// sendState reports one entity's state. Failing to read a state is logged
// and skipped; only a broken connection is an error.
func (c *clientConn) sendState(e entity) error {
	msgType, w, err := e.stateMessage()
	if err != nil {
		c.sat.log.Printf("entity %#x state not reported: %v", e.entityKey(), err)
		return nil
	}
	if msgType == 0 {
		return nil
	}
	return c.send(msgType, w)
}

// entityCommand runs a command from Home Assistant. A command that cannot be
// executed is logged and does not close the connection.
func (c *clientConn) entityCommand(msgType int, payload []byte) error {
	m, err := parseMessage(payload)
	if err != nil {
		return fmt.Errorf("parse command %d: %w", msgType, err)
	}
	key := uint32(m.uvarint(1))
	e := c.sat.entityByKey(key)
	if e == nil || e.commandType() != msgType {
		c.sat.log.Printf("entity: command %d for unknown entity key %#x ignored", msgType, key)
		return nil
	}
	if err := e.command(m); err != nil {
		c.sat.log.Printf("entity %#x: command not executed: %v", key, err)
		return nil
	}
	c.sat.publish(e)
	return nil
}

// publish tells every client that watches states about the entity's state.
func (s *satellite) publish(e entity) {
	for _, c := range s.watchers() {
		if err := c.sendState(e); err != nil {
			s.log.Printf("entity %#x: report state to %s: %v", e.entityKey(), c.conn.RemoteAddr(), err)
		}
	}
}

// refreshSensors reports all sensor values every interval until ctx ends.
func (s *satellite) refreshSensors(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, e := range s.entities {
				if _, ok := e.(sensorEntity); ok {
					s.publish(e)
				}
			}
		}
	}
}

func (s *satellite) addWatcher(c *clientConn) {
	s.mu.Lock()
	s.watching[c] = struct{}{}
	s.mu.Unlock()
}

func (s *satellite) removeWatcher(c *clientConn) {
	s.mu.Lock()
	delete(s.watching, c)
	s.mu.Unlock()
}

func (s *satellite) watchers() []*clientConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*clientConn, 0, len(s.watching))
	for c := range s.watching {
		out = append(out, c)
	}
	return out
}
