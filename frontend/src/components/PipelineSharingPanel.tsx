/*
 * Copyright 2026 The Kubeflow Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 * https://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

import * as React from 'react';
import { useMutation } from '@tanstack/react-query';
import {
  Alert,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogContentText,
  DialogTitle,
} from '@mui/material';
import { V2Pipeline } from 'src/apisv2/pipeline';
import BusyButton from 'src/atoms/BusyButton';
import {
  getSharedFromNamespace,
  SharedNamespacesInput,
  sharingErrorToMessage,
  validateSharedNamespaces,
} from 'src/components/PipelineSharing';
import { Apis } from 'src/lib/Apis';
import { BuildInfoContext } from 'src/lib/BuildInfo';
import { NamespaceContext } from 'src/lib/KubeflowClient';

interface ManageSharingDialogProps {
  pipeline: V2Pipeline;
  onClose: () => void;
  onSaved: (pipeline: V2Pipeline) => void;
}

function ManageSharingDialog({ pipeline, onClose, onSaved }: ManageSharingDialogProps) {
  const [namespaces, setNamespaces] = React.useState(pipeline.sharing?.namespaces ?? []);
  const mutation = useMutation<V2Pipeline, string, string[]>({
    mutationFn: async (nextNamespaces) => {
      try {
        // An empty `sharing` wrapper revokes every grant; omitting it would keep them.
        return await Apis.pipelineServiceApiV2.updatePipeline(pipeline.pipeline_id!, {
          sharing: { namespaces: nextNamespaces },
        });
      } catch (err) {
        throw await sharingErrorToMessage(err);
      }
    },
    onSuccess: (updated, nextNamespaces) => {
      onSaved({ ...pipeline, ...updated, sharing: { namespaces: nextNamespaces } });
    },
  });
  const validationError = validateSharedNamespaces(namespaces, pipeline.namespace);

  return (
    <Dialog open={true} onClose={onClose} fullWidth={true} maxWidth='sm'>
      <DialogTitle>Manage sharing</DialogTitle>
      <DialogContent>
        <DialogContentText style={{ marginBottom: 16 }}>
          {`Owner namespace: ${pipeline.namespace}. Save with no namespaces to stop sharing.`}
        </DialogContentText>
        <SharedNamespacesInput
          id='manageSharedNamespaces'
          namespaces={namespaces}
          onChange={setNamespaces}
          ownerNamespace={pipeline.namespace}
          disabled={mutation.isPending}
        />
        {mutation.isError && (
          <Alert severity='error' role='alert' style={{ marginTop: 16 }}>
            {`Failed to update sharing: ${mutation.error}`}
          </Alert>
        )}
      </DialogContent>
      <DialogActions>
        <Button onClick={onClose} color='secondary' disabled={mutation.isPending}>
          Cancel
        </Button>
        <BusyButton
          id='saveSharingBtn'
          title='Save'
          busy={mutation.isPending}
          disabled={!!validationError}
          onClick={() => mutation.mutate(namespaces)}
        />
      </DialogActions>
    </Dialog>
  );
}

interface PipelineSharingPanelProps {
  pipeline: V2Pipeline | null;
  onPipelineUpdated: (pipeline: V2Pipeline) => void;
}

/**
 * Sharing state for a private pipeline in multi-user mode: owners see the grants and can change
 * them, consumers see the owner and that the pipeline is read-only for them.
 */
export function PipelineSharingPanel({ pipeline, onPipelineUpdated }: PipelineSharingPanelProps) {
  const buildInfo = React.useContext(BuildInfoContext);
  const namespace = React.useContext(NamespaceContext);
  const [dialogOpen, setDialogOpen] = React.useState(false);

  if (!buildInfo?.apiServerMultiUser || !pipeline?.namespace) {
    return null;
  }

  const sharedFrom = getSharedFromNamespace(pipeline, namespace);
  if (sharedFrom) {
    return (
      <Alert severity='info' data-testid='pipeline-sharing-consumer' style={{ margin: '0 20px' }}>
        {`Shared from ${sharedFrom}. You can view this pipeline and create runs from it. Only the owner namespace can upload versions, delete it or change sharing.`}
      </Alert>
    );
  }

  const grants = pipeline.sharing?.namespaces ?? [];
  return (
    <>
      <Alert
        severity='info'
        icon={false}
        data-testid='pipeline-sharing-owner'
        style={{ margin: '0 20px' }}
        action={
          <Button id='manageSharingBtn' color='primary' onClick={() => setDialogOpen(true)}>
            Manage sharing
          </Button>
        }
      >
        {grants.length ? `Shared with: ${grants.join(', ')}` : 'Not shared with other namespaces.'}
      </Alert>
      {dialogOpen && (
        <ManageSharingDialog
          pipeline={pipeline}
          onClose={() => setDialogOpen(false)}
          onSaved={(updated) => {
            setDialogOpen(false);
            onPipelineUpdated(updated);
          }}
        />
      )}
    </>
  );
}
