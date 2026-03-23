import os
import time
import logging
from prometheus_client import start_http_server, Gauge, Info
from pykumo.py_kumo_cloud_account import KumoCloudAccount

logging.basicConfig(level=logging.INFO, format='%(asctime)s - %(name)s - %(levelname)s - %(message)s')
logger = logging.getLogger(__name__)

# Define Prometheus metrics
temp_g = Gauge('kumo_room_temperature_celsius', 'Current room temperature', ['unit_name'])
sensor_temp_g = Gauge('kumo_sensor_temperature_celsius', 'Remote sensor temperature', ['unit_name'])
humidity_g = Gauge('kumo_humidity_percent', 'Remote sensor humidity', ['unit_name'])
heat_sp_g = Gauge('kumo_setpoint_heat_celsius', 'Heat setpoint', ['unit_name'])
cool_sp_g = Gauge('kumo_setpoint_cool_celsius', 'Cool setpoint', ['unit_name'])
standby_g = Gauge('kumo_standby_status', 'Standby status (1 if standby, 0 otherwise)', ['unit_name'])
filter_g = Gauge('kumo_filter_dirty', 'Filter dirty status (1 if dirty, 0 otherwise)', ['unit_name'])
defrost_g = Gauge('kumo_defrost_active', 'Defrost status', ['unit_name'])
battery_g = Gauge('kumo_sensor_battery_percent', 'Sensor battery', ['unit_name'])
rssi_g = Gauge('kumo_wifi_rssi', 'WiFi signal strength (dBm)', ['unit_name'])
mode_i = Info('kumo_mode', 'Current mode', ['unit_name'])
fan_speed_i = Info('kumo_fan_speed', 'Current fan speed', ['unit_name'])
vane_dir_i = Info('kumo_vane_direction', 'Current vane direction', ['unit_name'])
runstate_i = Info('kumo_runstate', 'Current run state', ['unit_name'])

import ipaddress

def main():
    username = os.environ.get('KUMO_USERNAME')
    password = os.environ.get('KUMO_PASSWORD')
    
    if not username or not password:
        logger.error("KUMO_USERNAME and KUMO_PASSWORD environment variables are required.")
        exit(1)

    port = int(os.environ.get('EXPORTER_PORT', 9555))
    start_http_server(port)
    logger.info(f"Prometheus exporter started on port {port}")

    ips_str = os.environ.get('KUMO_IPS', '192.168.13.91,192.168.13.113,192.168.13.143,192.168.13.165,192.168.13.225')
    candidate_ips = {}
    for ip in ips_str.split(','):
        ip = ip.strip()
        if ip:
            candidate_ips[ip] = ip

    logger.info("Authenticating via Kumo Cloud V3 API...")
    account = KumoCloudAccount(username, password)
    
    logger.info(f"Scanning the designated indoor unit IPs: {ips_str} ...")
    if not account.try_setup_v3_only(candidate_ips=candidate_ips):
        logger.error("Failed to authenticate or find any local units. (Check KUMO_IPS or credentials)")
        exit(1)

    logger.info("Fetching indoor units...")
    kumos = account.make_pykumos()
    
    for name, unit in kumos.items():
        logger.info(f"Found unit: {name} at {unit.get_address()}")

    # Refresh interval
    sleep_interval = int(os.environ.get('KUMO_REFRESH_INTERVAL', 60))

    while True:
        for name, unit in kumos.items():
            try:
                success = unit.update_status()
                if not success:
                    logger.warning(f"Failed to update status for {name}")
                    continue
                
                # Room Temperature
                t = unit.get_current_temperature()
                if t is not None:
                    temp_g.labels(name).set(t)
                
                # Remote Sensor Temperature
                stemp = unit.get_current_sensor_temperature()
                if stemp is not None:
                    sensor_temp_g.labels(name).set(stemp)
                    
                # Remote Sensor Humidity
                hum = unit.get_current_humidity()
                if hum is not None:
                    humidity_g.labels(name).set(hum)
                    
                # Heat Setpoint
                h_sp = unit.get_heat_setpoint()
                if h_sp is not None:
                    heat_sp_g.labels(name).set(h_sp)
                    
                # Cool Setpoint
                c_sp = unit.get_cool_setpoint()
                if c_sp is not None:
                    cool_sp_g.labels(name).set(c_sp)
                    
                # Indicators
                standby_status = unit.get_standby()
                if standby_status is not None:
                    standby_g.labels(name).set(1 if standby_status else 0)
                    
                filter_status = unit.get_filter_dirty()
                if filter_status is not None:
                    filter_g.labels(name).set(1 if filter_status else 0)
                    
                defrost_status = unit.get_defrost()
                if defrost_status is not None:
                    defrost_g.labels(name).set(1 if defrost_status else 0)
                
                # Battery
                bat = unit.get_sensor_battery()
                if bat is not None:
                    battery_g.labels(name).set(bat)
                    
                # WiFi RSSI
                if hasattr(unit, '_profile') and 'wifiRSSI' in unit._profile:
                    rssi = unit._profile.get('wifiRSSI')
                    if rssi is not None:
                        rssi_g.labels(name).set(rssi)
                
                # String Enums/Info
                mode_i.labels(name).info({'mode': str(unit.get_mode())})
                fan_speed_i.labels(name).info({'fan_speed': str(unit.get_fan_speed())})
                vane_dir_i.labels(name).info({'vane_direction': str(unit.get_vane_direction())})
                runstate_i.labels(name).info({'runstate': str(unit.get_runstate())})
                
            except Exception as e:
                logger.error(f"Error scraping unit {name}: {e}")
                
        time.sleep(sleep_interval)

if __name__ == '__main__':
    main()
