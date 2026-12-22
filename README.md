# Machine Monitoring Dashboard

Shows every machine on one screen as running, idle, stopped or without signal, live from the machines' own signals. It keeps each state with its start and end, so you can also see where the hours of last week went.

**Status:** compiled with Go 1.27.5 and checked on Windows on 22 December 2026 by an automated run
through its pages, forms and API with test data, plus unit tests for silence, cycle signals, counters,
working hours and MTConnect documents. The MTConnect reader was tested with hand-written sample documents
and a local test server, never with a real agent or machine. It has not been used in production: try it
with your own machines first.

## Features

- **Live board**: one tile per machine with state, time in this state, program, alarm text, parts today and a strip of the last 8 hours.
- **Needs attention** list with the longest problem first, and the name of the person who looks after it.
- **Wall view** for a large screen on the shop floor.
- **Four ways to get the state**: state signals, signal tower lamps or one signal per cycle through the JSON API, or reading an MTConnect agent. Machines without a connection can be set by hand.
- **Silence is shown as silence**: a machine that stops talking is not shown as running.
- **Planned time off** for no orders, maintenance or setup. It raises no alarm and does not count.
- **Day chart** with one coloured row per machine from midnight to midnight.
- **State log** with search and CSV export.
- **Utilisation report** by machine, day and hour, with stops, mean time between stops, mean stop time and the alarms that cost most.
- **Explain a lost signal** afterwards, with name and reason, when a person knows what the machine did.

## The four states

| State | Meaning |
|---|---|
| Running | producing |
| Idle | on and healthy, but not producing |
| Stopped | alarm, fault or emergency stop |
| No signal | nothing usable was received, so the real state is unknown |

## Connect a machine

Choose the source on the machine page.

| Source | How it works | After the longest normal silence |
|---|---|---|
| State signals | your controller, gateway or script sends the state to `/api/v1/signals`, on every change and as a sign of life | No signal |
| Cycle signals | one call to `/api/v1/cycles` for each finished cycle, for example from a relay on an old press | Idle since the last cycle |
| MTConnect agent | this program reads `/current` of the agent every few seconds over HTTP | No signal |
| By hand | an operator presses the state on the machine page | not watched |

A sender that reports changes only needs the silence 0. The board then keeps the last state even when the sender has failed.

**Signal tower.** Send `lights` instead of `state`. Red means stopped, else amber means idle, else green means running. No lamp means idle. Flashing lamps are not decoded: the sender must decide.

**MTConnect.** Availability other than AVAILABLE gives no signal. A triggered emergency stop gives stopped. Execution ACTIVE gives running. Otherwise any Condition reported as Fault gives stopped, and every other execution value gives idle. With several paths in one device, one active path is enough for running. The first PartCount is used as the part counter.

## Rules and formulas

- Measured time = running + idle + stopped. Utilisation = running ÷ measured time.
- Known state = measured time ÷ (measured time + no signal).
- Mean time between stops = running ÷ number of stops. Mean stop = stopped ÷ number of stops. A stop counts in the period in which it began.
- Planned time off is taken out of idle, stopped and no signal. Running time always counts.
- Totals are made from the added times. Percentages are never averaged.
- Working hours are set for each weekday and may pass midnight. The report counts working hours unless you choose all 24 hours. Changed working hours also apply to past days.
- A machine with state signals keeps its last state for the longest normal silence, and is without signal after that. With cycle signals, running begins one normal cycle before the first signal and ends at the last one.
- A part counter that goes down is taken as a reset, and its new value is added. The first value only sets the start. Parts are stored per clock hour and count when that hour touches the working hours.
- A signal that is older than the last one, or more than 2 minutes in the future, is refused.
- The first alarm text of a stop is kept, because it is usually the cause.
- The time of the last signal is written to disk once a minute. After a crash, a machine can therefore appear without signal up to a minute too early.
- States are kept in the state log. The audit trail holds what people change: machines, time off, manual states and explanations.

<!-- included -->
## Included in the application

- Setup page that creates the first administrator with a one-time code from the console
- Users with four roles, password change and an administrator page to manage them
- API tokens with their own role, which can be revoked at any time
- Audit trail of changes, with who, when and what
- Download of a backup of all records from the browser
- Pages that adapt to phones, tablets and wide screens, and a print layout
- One program file with all pages inside: no database server, no Node.js, no Docker, no third-party packages
<!-- /included -->

## Run

Needs Go 1.24 or later and nothing else.

    go run .

Open http://127.0.0.1:8013 and enter the setup code printed in the terminal. Set the working hours, add the machines, then create an API token with the role Operator for the senders.

| Variable | Default | Meaning |
|---|---|---|
| `ADDR` | `127.0.0.1:8013` | listen address |
| `DATA_DIR` | `data` | data folder; one running copy per folder |
| `TLS_CERT`, `TLS_KEY` | – | serve HTTPS |
| `COOKIE_SECURE` | – | set to `true` behind an HTTPS proxy |

Run the unit tests with `go test ./...`

<!-- pages -->
## Pages

| Page | Address | Lowest role |
|---|---|---|
| Live board | `/dashboard` | Viewer |
| Wall view | `/wall` | Viewer |
| Day chart | `/day` | Viewer |
| State log | `/log` | Viewer |
| Utilisation report | `/reports` | Viewer |
| Machines | `/machines` | Viewer |
| Working hours and rules | `/settings` | Production engineer |
| Users | `/admin/users` | Administrator |
| API tokens | `/admin/tokens` | Administrator |
| Audit trail | `/admin/audit` | Administrator |
| Download backup | `/admin/backup` | Administrator |
| Public start page | `/` | none |
| Health check | `/healthz` | none |
<!-- /pages -->

## Roles

| Role | Can do |
|---|---|
| Viewer | see the board, charts, log and reports |
| Operator | also look after a machine, plan time off, enter states by hand; the role for tokens that send signals |
| Production engineer | also machines, connection test, working hours, explain lost signals |
| Administrator | also users, API tokens, audit trail, backup |

## API

Create a token under API tokens.

    TOKEN=...
    BASE=http://127.0.0.1:8013/api/v1

    # state: running, idle, stopped or offline. program, mode, message, counter and at are optional
    curl -X POST $BASE/signals -H "Authorization: Bearer $TOKEN" \
      -d '{"machine":"CNC-01","state":"stopped","program":"O1001","message":"1010 Spindle overload","counter":340}'
    {"changed":true,"machine":"CNC-01","parts_added":0,"since":"2026-12-22T09:14:03Z","state":"stopped"}

    # signal tower
    curl -X POST $BASE/signals -H "Authorization: Bearer $TOKEN" \
      -d '{"machine":"CNC-01","lights":{"red":false,"amber":false,"green":true}}'

    # one finished cycle with 2 parts
    curl -X POST $BASE/cycles -H "Authorization: Bearer $TOKEN" -d '{"machine":"PR-01","parts":2}'

    # live board, states of one machine, utilisation (hours=all for all 24 hours)
    curl "$BASE/machines?area=Milling" -H "Authorization: Bearer $TOKEN"
    curl "$BASE/machines/CNC-01/log?from=2026-12-21&to=2026-12-22" -H "Authorization: Bearer $TOKEN"
    curl "$BASE/utilisation?from=2026-12-15&to=2026-12-21" -H "Authorization: Bearer $TOKEN"

`counter` is the value of a part counter that only goes up. `at` is a time such as `2026-12-22T09:14:03Z`; without it the time of arrival is used. Give `at` with a cycle signal if the sender may repeat a call: a second signal with the same time is ignored.

<!-- endpoints -->
### All API endpoints

| Method | Address | Lowest role |
|---|---|---|
| POST | `/api/v1/signals` | Operator |
| POST | `/api/v1/cycles` | Operator |
| GET | `/api/v1/machines` | Viewer |
| GET | `/api/v1/machines/{code}/log` | Viewer |
| GET | `/api/v1/utilisation` | Viewer |
<!-- /endpoints -->

## Limits

- This is information for people, not a safety function. Never use it to stop or release a machine.
- No OPC UA, Modbus, FANUC FOCAS or PLC driver. Such machines need a gateway or script that calls the API.
- MTConnect agents are polled with `current`. A state that is shorter than the time between two readings can be missed. The streaming mode and assets are not used.
- No email or SMS messages. The board refreshes itself every 5 seconds.
- Utilisation is not OEE: speed and quality are not judged.
- All history is held in memory. Set the days to keep under Working hours and rules. How many machines one computer can serve was not measured.
- One set of working hours for the whole site, without a holiday calendar. Plan time off for holidays.

<!-- zenvosoft -->
## Data and security

- Data is stored in the data folder. Every change is written to disk before it is confirmed, and replayed after a crash.
- Passwords are stored as salted PBKDF2-SHA256 hashes with 600,000 rounds. API tokens are stored as hashes only.
- Sign-in is blocked for a few minutes after repeated wrong passwords, and sessions end after 12 hours.
- Forms are protected against cross-site requests, and pages are sent with a content security policy.
- The server listens on this computer only until you change `ADDR`. Turn on HTTPS before you use it over a network.
- To restore the records, save the backup as `snapshot.json` in an empty data folder and start the application. Files that the application keeps outside its records, where it has any, must be copied separately.

## Project layout

    main.go                 settings and start
    internal/domain/        records, business rules and calculations
    internal/handlers/      pages, forms, CSV exports and JSON API
    internal/platform/      storage, sign-in, audit trail and web server
    ui/templates/           HTML pages
    ui/static/              styles

Build one program file with `go build -trimpath -o bin/ .`

## About Zenvosoft

[Zenvosoft](https://www.zenvosoft.com) provides engineering and technology services for small and medium
businesses, with 20+ years of experience in software, automation and IT projects. We start with the work
your team does today, agree on a measurable result, and hand over code and documentation your team can maintain.

**What we do**

- [AI engineering](https://www.zenvosoft.com/services/ai-solutions)
- [Factory automation](https://www.zenvosoft.com/services/factory-automation)
- [Custom software](https://www.zenvosoft.com/services/custom-software-development)
- [Business automation](https://www.zenvosoft.com/services/business-process-automation)
- [Cloud and DevOps](https://www.zenvosoft.com/services/cloud-devops)
- [Data and analytics](https://www.zenvosoft.com/services/data-engineering-analytics)
- [Managed IT and security](https://www.zenvosoft.com/services/managed-it-cybersecurity)
- [Digital platforms](https://www.zenvosoft.com/services/commerce-digital-platforms)
- [SEO, technical SEO and AEO](https://www.zenvosoft.com/services/seo-technical-seo-aeo)

## Contact

Do you want this application adapted to your site, connected to your machines or ERP, or installed for you?

- Contact page: https://www.zenvosoft.com/contact
- Email: [hello@zenvosoft.com](mailto:hello@zenvosoft.com)
- Website: https://www.zenvosoft.com

## Contributors

Designed, written and maintained by **Zenvosoft**.

Copyright 2026 Zenvosoft.
<!-- /zenvosoft -->
