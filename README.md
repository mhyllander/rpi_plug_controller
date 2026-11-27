# RPi Plug Controller

A small service for a Raspberry Pi that switches smart plugs based on humidity
sensors. Sensors report humidity readings over HTTP. Each sensor is linked to
one or more plugs with a `min` and `max` threshold:

* value > `max`: the sensor wants the plug **on**
* value <= `min`: the sensor wants the plug **off**
* otherwise: the sensor keeps its previous state (initially off)

A plug is turned on if any linked sensor wants it on. The plug is notified
(`GET http://<plug-ip>/relay/0?turn=on|off`) when its state changes, and
refreshed every 60 minutes otherwise. A failed notification is retried with
the next sensor reading.

A status page showing all sensors and plugs is served at `/`. Plugs and
sensor/plug links can be added and removed on the page, and the thresholds of
all links are edited in one form. The page adapts to mobile screens.

A sensor can be linked to several plugs, and a plug to several sensors. A new
link for a known sensor starts with the sensor's last reading.

## Running

    make build        # bin/plugs_controller
    make build-rpi    # arm64/plugs_controller
    bin/plugs_controller [-db plugs.db] [-log-level info] [-plug-port 80]

The SQLite database defaults to `$PLUGS_DB`, or `plugs.db`. The server listens
on port 3333.

## API

All endpoints are on port 3333. Parameters are part of the path. Successful
calls return `204 No Content`. Invalid input returns `400`: a `min`, `max` or
`value` that is not a finite number, `min` greater than `max`, or an
`ipAddress` that is not an IP address. A database failure returns `500`.

### Plugs

| Method   | Path                          | Description                           |
|----------|-------------------------------|---------------------------------------|
| `GET`    | `/plug/{plugId}/ip/{ipAddress}` | Register a plug, or update its IP address |
| `DELETE` | `/plug/{plugId}`              | Delete a plug and its sensor links    |

### Sensors

| Method   | Path                                                  | Description |
|----------|-------------------------------------------------------|-------------|
| `GET`    | `/sensor/{sensorId}/plug/{plugId}/min/{min}/max/{max}` | Link a sensor to a plug with thresholds, or update them |
| `GET`    | `/sensor/{sensorId}/value/{value}`                    | Submit a humidity reading. The sensor's IP address is taken from the request. |
| `DELETE` | `/sensor/{sensorId}/{plugId}`                         | Remove the link between a sensor and a plug |
| `DELETE` | `/sensor/{sensorId}`                                  | Remove the sensor from all plugs |

Plugs affected by a deleted sensor are re-evaluated. A plug must be registered
before a sensor reading can switch it.

### Example

    curl localhost:3333/plug/fan/ip/192.168.1.50
    curl localhost:3333/sensor/bathroom/plug/fan/min/55/max/70
    curl localhost:3333/sensor/bathroom/value/72.5
    curl -X DELETE localhost:3333/sensor/bathroom/fan

## Web form API

The status page submits forms to these endpoints. They take
`application/x-www-form-urlencoded` bodies and redirect to `/` with
`303 See Other` on success. Invalid input returns `400` with a message.

| Method | Path                                      | Form fields                          | Description                                    |
|--------|-------------------------------------------|--------------------------------------|------------------------------------------------|
| `POST` | `/plugs`                                  | `plugId`, `ipAddress`                | Register a plug, or update its IP address      |
| `POST` | `/plug/{plugId}/delete`                   |                                      | Delete a plug and its sensor links             |
| `POST` | `/sensors`                                | `sensorId`, `plugId`, `min`, `max`   | Link a sensor to a plug, or update thresholds  |
| `POST` | `/sensors/thresholds`                     | `sensorId`, `plugId`, `min`, `max`   | Update the thresholds of several links         |
| `POST` | `/sensor/{sensorId}/plug/{plugId}/delete` |                                      | Remove the link between a sensor and a plug    |

`/sensors/thresholds` takes the four fields once per link, in the same order.
All links are validated before any of them are stored. Links that no longer
exist, or whose thresholds are unchanged, are skipped.

### Form example

    curl -d plugId=fan -d ipAddress=192.168.1.50 localhost:3333/plugs
    curl -d sensorId=bathroom -d plugId=fan -d min=55 -d max=70 localhost:3333/sensors
    curl -d sensorId=bathroom -d plugId=fan -d min=50 -d max=65 \
         -d sensorId=kitchen -d plugId=fan -d min=60 -d max=75 \
         localhost:3333/sensors/thresholds
    curl -X POST localhost:3333/sensor/bathroom/plug/fan/delete
