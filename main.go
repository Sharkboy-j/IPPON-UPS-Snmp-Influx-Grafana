package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gosnmp/gosnmp"
	influxdb2 "github.com/influxdata/influxdb-client-go/v2"
	"github.com/influxdata/influxdb-client-go/v2/api"
	"gopkg.in/yaml.v3"
)

// В EPPC-MIB оба статуса начинаются с 1. Код 0 зарезервирован для «Нет данных».
const statusNoData int64 = 0

type Config struct {
	SNMP struct {
		Target    string `yaml:"target"`
		Port      uint16 `yaml:"port"`
		Community string `yaml:"community"`
		Version   string `yaml:"version"`
		Timeout   int    `yaml:"timeout"`
		Retries   int    `yaml:"retries"`
		Repeat    int64  `yaml:"repeatEverySecond"`
	} `yaml:"snmp"`
	OIDs []struct {
		OID string `yaml:"oid"`
	} `yaml:"oids"`
	PositiveOnly []struct {
		Metric string `yaml:"tne"`
	} `yaml:"toNullIfBelowZero"`
}

func loadConfig(filename string) (*Config, error) {
	configYAML, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}

	config := &Config{}
	if err := yaml.Unmarshal(configYAML, config); err != nil {
		return nil, err
	}
	if config.SNMP.Repeat <= 0 || config.SNMP.Timeout <= 0 || config.SNMP.Retries < 0 {
		return nil, fmt.Errorf("ожидаются положительные repeatEverySecond и timeout, retries не может быть отрицательным")
	}
	if len(config.OIDs) == 0 {
		return nil, fmt.Errorf("список OID пуст")
	}
	return config, nil
}

func loadMetricNames(filename string) (map[string]string, error) {
	mib, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}

	var oidByName map[string]string
	if err := yaml.Unmarshal(mib, &oidByName); err != nil {
		return nil, err
	}
	if len(oidByName) == 0 {
		return nil, fmt.Errorf("пустая таблица OID")
	}

	names := make(map[string]string, len(oidByName))
	for name, oid := range oidByName {
		names[strings.TrimPrefix(oid, ".")] = name
	}
	return names, nil
}

func main() {
	config, err := loadConfig("config.yml")
	if err != nil {
		log.Fatalf("Ошибка загрузки конфигурации: %v", err)
	}
	names, err := loadMetricNames("mibs/EPPC-MIB.yaml")
	if err != nil {
		log.Fatalf("Ошибка загрузки MIB: %v", err)
	}

	var version gosnmp.SnmpVersion
	switch config.SNMP.Version {
	case "1":
		version = gosnmp.Version1
	case "2c":
		version = gosnmp.Version2c
	default:
		log.Fatalf("Неподдерживаемая версия SNMP: %s", config.SNMP.Version)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Настройка подключения SNMP
	params := &gosnmp.GoSNMP{
		Context:   ctx,
		Target:    config.SNMP.Target,
		Port:      config.SNMP.Port,
		Community: config.SNMP.Community,
		Version:   version,
		Timeout:   time.Duration(config.SNMP.Timeout) * time.Second,
		Retries:   config.SNMP.Retries,
	}

	// Подключение к SNMP-устройству
	if err := params.Connect(); err != nil {
		log.Fatalf("Ошибка подключения к SNMP-устройству: %v", err)
	}
	defer func() {
		if err := params.Conn.Close(); err != nil {
			log.Printf("Ошибка закрытия соединения SNMP: %v", err)
		}
	}()

	client := influxdb2.NewClient(os.Getenv("INFLUX_DBURL"), os.Getenv("INFLUX_TOKEN"))
	defer client.Close()
	writer := client.WriteAPIBlocking(os.Getenv("INFLUX_ORG"), os.Getenv("INFLUX_BUCKET"))
	log.Print("Экспортёр ИБП запущен")
	pollUPS(ctx, params, config, names, writer)
}

func pollUPS(ctx context.Context, snmp *gosnmp.GoSNMP, config *Config, names map[string]string, writer api.WriteAPIBlocking) {
	interval := time.Duration(config.SNMP.Repeat) * time.Second
	metrics := make(map[string]any)
	for ctx.Err() == nil {
		clear(metrics)
		startedAt := time.Now()
		err := readUPS(snmp, config, names, metrics)
		if ctx.Err() != nil {
			return
		}

		measuredAt := time.Now()
		if err != nil {
			log.Printf("Ошибка опроса ИБП: %v", err)
			// Повторы SNMP могут занять несколько секунд. Отмечаем начало пропуска без частичных показаний.
			measuredAt = startedAt
			clear(metrics)
			metrics["upsESystemStatus"] = statusNoData
			metrics["upsEBatteryStatus"] = statusNoData
		}

		nextPoll := time.After(interval)
		if len(metrics) > 0 {
			point := influxdb2.NewPoint("ups_data", nil, metrics, measuredAt)
			if err := writer.WritePoint(ctx, point); err != nil && ctx.Err() == nil {
				log.Printf("Ошибка записи в InfluxDB: %v", err)
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-nextPoll:
		}
	}
}

func readUPS(snmp *gosnmp.GoSNMP, config *Config, names map[string]string, metrics map[string]any) error {
	collect := func(pdu gosnmp.SnmpPDU) error {
		name := metricName(pdu.Name, names)
		switch pdu.Type {
		case gosnmp.Null, gosnmp.EndOfMibView, gosnmp.NoSuchInstance, gosnmp.NoSuchObject:
			return nil
		case gosnmp.Integer, gosnmp.Counter32, gosnmp.Gauge32, gosnmp.TimeTicks, gosnmp.Counter64,
			gosnmp.Uinteger32, gosnmp.OpaqueFloat, gosnmp.OpaqueDouble, gosnmp.IPAddress, gosnmp.OctetString:
			metrics[name] = pdu.Value
		default:
			if raw, ok := pdu.Value.([]byte); ok {
				metrics[name] = hex.EncodeToString(raw)
			} else {
				metrics[name] = fmt.Sprintf("unknown: %v", pdu.Value)
			}
		}
		return nil
	}

	for _, root := range config.OIDs {
		if err := snmp.Walk(root.OID, collect); err != nil {
			return fmt.Errorf("OID %s: %w", root.OID, err)
		}
	}

	if len(metrics) == 0 {
		return fmt.Errorf("SNMP не вернул ни одного показания")
	}
	for _, rule := range config.PositiveOnly {
		if nonPositive(metrics[rule.Metric]) {
			delete(metrics, rule.Metric)
		}
	}
	return nil
}

func metricName(oid string, names map[string]string) string {
	oid = strings.TrimPrefix(oid, ".")
	if name := names[oid]; name != "" {
		return name
	}
	if lastDot := strings.LastIndexByte(oid, '.'); lastDot > 0 {
		if name := names[oid[:lastDot]]; name != "" {
			return name
		}
	}
	return strings.TrimSuffix(oid, ".0")
}

func nonPositive(measurement any) bool {
	switch number := measurement.(type) {
	case int:
		return number <= 0
	case int64:
		return number <= 0
	case uint:
		return number == 0
	case uint32:
		return number == 0
	case uint64:
		return number == 0
	case float32:
		return number <= 0
	case float64:
		return number <= 0
	default:
		return false
	}
}
