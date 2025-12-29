#!/bin/bash

set -e

source .env

JIT_CONFIG=$(gh api \
  --method POST \
  -H "Accept: application/vnd.github+json" \
  -H "X-GitHub-Api-Version: 2022-11-28" \
  /repos/$GITHUB_REPOSITORY/actions/runners/generate-jitconfig \
  --input - <<< "{
  \"name\": \"$USER runner $RANDOM\",
  \"runner_group_id\": 1,
  \"labels\": [
    \"self-hosted\"
  ],
  \"work_folder\": \"_work\"
}" | jq -r .encoded_jit_config)

ENV_FILE_CONTENT="RBE_INSTANCE=$RBE_INSTANCE
RBE_SERVICE=$RBE_SERVICE
RBE_IMAGE=$DOCKER_IMAGE
GOOGLE_APPLICATION_CREDENTIALS=/tmp/keys/key.json"
cp -f $HOME/.config/gcloud/application_default_credentials.json /tmp/key.json
chmod 777 /tmp/key.json
echo "$ENV_FILE_CONTENT" > /tmp/.env

docker run -u nobody:nogroup --rm \
  -v /tmp/key.json:/tmp/keys/key.json:ro \
  -v /tmp/.env:/home/runner/.env:ro \
  -v `pwd`/output:/output \
  $DOCKER_IMAGE \
  /home/runner/run.sh --jitconfig "$JIT_CONFIG"