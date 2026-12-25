#!/bin/sh
set -eu
exec /bin/sh "$(dirname "$0")/native-apn-same-profile-trial.sh" field-ready
