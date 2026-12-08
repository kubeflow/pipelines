/*
 * Copyright 2018 The Kubeflow Authors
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
import ArrowRight from '@mui/icons-material/ArrowRight';
import ChevronLeft from '@mui/icons-material/ChevronLeft';
import ChevronRight from '@mui/icons-material/ChevronRight';
import FilterIcon from '@mui/icons-material/FilterList';
import Input from '../atoms/Input';
import Separator from '../atoms/Separator';
import { ListRequest } from '../lib/Apis';
import { PaginationRestartRequired } from '../lib/Pagination';
import { classes, stylesheet } from 'typestyle';
import { fonts, fontsize, dimension, commonCss, color, padding, zIndex } from '../Css';
import { LocalStorage } from '../lib/LocalStorage';
import { logger } from '../lib/Utils';
import { debounce } from 'lodash';
import {
  Alert,
  InputAdornment,
  Checkbox,
  CircularProgress,
  IconButton,
  MenuItem,
  Radio,
  TableSortLabel,
  TextField,
  Tooltip,
} from '@mui/material';
import { CustomTableRow } from './CustomTableRow';
import { V2beta1Filter, V2beta1PredicateOperation } from 'src/apisv2beta1/filter';
import { ApiFilter, PredicateOp } from 'src/apis/filter';

export enum ExpandState {
  COLLAPSED,
  EXPANDED,
  NONE,
}

export interface Column {
  flex?: number;
  label: string;
  sortKey?: string;
  customRenderer?: React.FC<CustomRendererProps<any | undefined>>;
}

export interface CustomRendererProps<T> {
  value?: T;
  id: string;
}

export interface Row {
  expandState?: ExpandState;
  error?: string;
  id: string;
  otherFields: any[];
}

const rowHeight = 40;

export const css = stylesheet({
  cell: {
    $nest: {
      '&:not(:nth-child(2))': {
        color: color.inactive,
      },
    },
    alignSelf: 'center',
    borderBottom: 'initial',
    color: color.foreground,
    fontFamily: fonts.secondary,
    fontSize: fontsize.base,
    letterSpacing: 0.25,
    marginRight: 20,
    overflow: 'hidden',
    textOverflow: 'ellipsis',
    whiteSpace: 'nowrap',
  },
  columnName: {
    color: '#1F1F1F',
    fontSize: fontsize.small,
    fontWeight: 'bold',
    letterSpacing: 0.25,
    marginRight: 20,
    overflow: 'hidden',
    textOverflow: 'ellipsis',
    whiteSpace: 'nowrap',
  },
  emptyMessage: {
    padding: 20,
    textAlign: 'center',
  },
  expandButton: {
    marginRight: 10,
    padding: 3,
    transition: 'transform 0.3s',
  },
  expandButtonExpanded: {
    transform: 'rotate(90deg)',
  },
  expandButtonPlaceholder: {
    width: 54,
  },
  expandableContainer: {
    transition: 'margin 0.2s',
  },
  expandedContainer: {
    borderRadius: 10,
    boxShadow: '0 1px 2px 0 rgba(60,64,67,0.30), 0 1px 3px 1px rgba(60,64,67,0.15)',
    margin: '16px 2px',
  },
  expandedRow: {
    borderBottom: '1px solid transparent !important',
    boxSizing: 'border-box',
    height: '40px !important',
  },
  filterBorderRadius: {
    borderRadius: 8,
  },
  filterBox: {
    margin: '16px 0',
  },
  footer: {
    borderBottom: '1px solid ' + color.divider,
    fontFamily: fonts.secondary,
    height: 40,
    textAlign: 'right',
  },
  header: {
    borderBottom: 'solid 1px ' + color.divider,
    color: color.strong,
    display: 'flex',
    flex: '0 0 40px',
    lineHeight: '40px', // must declare px
  },
  noLeftPadding: {
    paddingLeft: 0,
  },
  noMargin: {
    margin: 0,
  },
  row: {
    $nest: {
      '&:hover': {
        backgroundColor: '#f3f3f3',
      },
      '&:hover a': {
        color: color.linkLight,
        cursor: 'pointer',
      },
    },
    borderBottom: '1px solid #ddd',
    display: 'flex',
    flexShrink: 0,
    height: rowHeight,
    outline: 'none',
  },
  rowsPerPage: {
    color: color.strong,
    height: dimension.xsmall,
    minWidth: dimension.base,
  },
  selected: {
    backgroundColor: color.activeBg,
  },
  selectionToggle: {
    marginRight: 12,
    overflow: 'initial', // Resets overflow from 'hidden'
  },
  verticalAlignInitial: {
    verticalAlign: 'initial',
  },
});

interface CustomTableProps {
  columns: Column[];
  disablePaging?: boolean;
  disableSelection?: boolean;
  disableSorting?: boolean;
  emptyMessage?: string;
  filterLabel?: string;
  filterActions?: React.ReactNode;
  getExpandComponent?: (index: number) => React.ReactNode;
  initialSortColumn?: string;
  initialSortOrder?: 'asc' | 'desc';
  initialFilterString?: string;
  isCalledByV1?: boolean;
  setFilterString?: (filterString: string) => void;
  noFilterBox?: boolean;
  reload: (request: ListRequest) => Promise<string>;
  rows: Row[];
  selectedIds?: string[];
  toggleExpansion?: (rowId: number) => void;
  updateSelection?: (selectedIds: string[]) => void;
  onPaginationRestart?: () => void;
  useRadioButtons?: boolean;
  disableAdditionalSelection?: boolean;
}

interface CustomTableState {
  paginationNotice?: string;
  paginationRestartFailed?: boolean;
  currentPage: number;
  filterString: string;
  filterStringEncoded: string;
  isBusy: boolean;
  maxPageIndex: number;
  sortOrder: 'asc' | 'desc';
  pageSize: number;
  sortBy: string;
  tokenList: string[];
}

export default class CustomTable extends React.Component<CustomTableProps, CustomTableState> {
  private _isMounted = true;

  /** Suppresses stale `isBusy` updates when reload() overlaps (e.g. React StrictMode remounts). */
  private _activeReloadGeneration = 0;
  private _paginationResetGeneration = 0;

  private _debouncedFilterRequest = debounce(
    (filterString: string) => this._requestFilter(filterString),
    300,
  );

  constructor(props: CustomTableProps) {
    super(props);

    this.state = {
      currentPage: 0,
      filterString: this.props.initialFilterString || '',
      filterStringEncoded:
        this.props.initialFilterString && this.props.isCalledByV1
          ? this._createAndEncodeFilterV1(this.props.initialFilterString)
          : this.props.initialFilterString
            ? this._createAndEncodeFilterV2(this.props.initialFilterString)
            : '',
      isBusy: false,
      maxPageIndex: Number.MAX_SAFE_INTEGER,
      pageSize: LocalStorage.getTablePageSize(this._getPageId()),
      sortBy:
        props.initialSortColumn || (props.columns.length ? props.columns[0].sortKey || '' : ''),
      sortOrder: props.initialSortOrder || 'desc',
      tokenList: [''],
    };
  }

  public handleSelectAllClick(event: React.ChangeEvent<HTMLInputElement>): void {
    if (this.props.disableSelection === true || this.state.paginationRestartFailed) {
      // This should be impossible to reach
      return;
    }
    const selectedIds = event.target.checked ? this.props.rows.map((v) => v.id) : [];
    if (this.props.updateSelection) {
      this.props.updateSelection(selectedIds);
    }
  }

  public handleClick(e: React.MouseEvent, id: string): void {
    if (this.props.disableSelection === true || this.state.paginationRestartFailed) {
      return;
    }

    let newSelected: string[];
    if (this.props.useRadioButtons) {
      newSelected = [id];
    } else {
      const selectedIds = this.props.selectedIds || [];
      const selectedIndex = selectedIds.indexOf(id);
      newSelected =
        selectedIndex === -1
          ? selectedIds.concat(id)
          : selectedIds.slice(0, selectedIndex).concat(selectedIds.slice(selectedIndex + 1));
    }

    if (this.props.updateSelection) {
      this.props.updateSelection(newSelected);
    }

    e.stopPropagation();
  }

  public isSelected(id: string): boolean {
    return !!this.props.selectedIds && this.props.selectedIds.indexOf(id) !== -1;
  }

  public componentDidMount(): void {
    this._isMounted = true;
    this._pageChanged(0);
  }

  public componentWillUnmount(): void {
    this._isMounted = false;
    this._debouncedFilterRequest.cancel();
  }

  public render(): React.JSX.Element {
    const { filterString, pageSize, sortBy, sortOrder } = this.state;
    const rows = this.state.paginationRestartFailed ? [] : this.props.rows;
    const numSelected = (this.props.selectedIds || []).length;
    const totalFlex = this.props.columns.reduce((total, c) => total + (c.flex || 1), 0);
    const widths = this.props.columns.map((c) => ((c.flex || 1) / totalFlex) * 100);

    return (
      <div className={commonCss.pageOverflowHidden}>
        {this.state.paginationNotice && (
          <Alert severity={this.state.paginationRestartFailed ? 'error' : 'info'} role='status'>
            {this.state.paginationNotice}
          </Alert>
        )}
        {/* Filter/Search bar */}
        {!this.props.noFilterBox && (
          <div
            style={
              this.props.filterActions
                ? { display: 'flex', alignItems: 'center', gap: 8 }
                : undefined
            }
          >
            <Input
              id='tableFilterBox'
              label={this.props.filterLabel || 'Filter'}
              height={48}
              maxWidth={'100%'}
              className={css.filterBox}
              sx={this.props.filterActions ? { flex: 1, minWidth: 0 } : undefined}
              slotProps={{
                inputLabel: { classes: { root: css.noMargin } },
                input: {
                  classes: {
                    notchedOutline: css.filterBorderRadius,
                    root: css.noLeftPadding,
                  },
                  startAdornment: (
                    <InputAdornment position='end'>
                      <FilterIcon style={{ color: color.lowContrast, paddingRight: 16 }} />
                    </InputAdornment>
                  ),
                },
              }}
              onChange={this.handleFilterChange}
              value={filterString}
              variant='outlined'
            />
            {this.props.filterActions && (
              <div style={{ flexShrink: 0 }}>{this.props.filterActions}</div>
            )}
          </div>
        )}
        {/* Header */}
        <div className={classes(css.header, this.props.disableSelection && padding(20, 'l'))}>
          {
            // Called as function to avoid breaking shallow rendering tests.
            HeaderRowSelectionSection({
              disableSelection: this.props.disableSelection,
              indeterminate: !!numSelected && numSelected < rows.length,
              isSelected: !!numSelected && numSelected === rows.length,
              onSelectAll: this.handleSelectAllClick.bind(this),
              showExpandButton: !!this.props.getExpandComponent,
              useRadioButtons: this.props.useRadioButtons,
              disableAdditionalSelection: this.props.disableAdditionalSelection,
            })
          }
          {this.props.columns.map((col, i) => {
            const isColumnSortable = !!this.props.columns[i].sortKey;
            const isCurrentSortColumn = sortBy === this.props.columns[i].sortKey;
            return (
              <div
                key={i}
                style={{ width: widths[i] + '%' }}
                className={css.columnName}
                title={
                  // Browser shows an info popup on hover.
                  // It helps when there's not enough space for full text.
                  col.label
                }
              >
                {this.props.disableSorting === true && col.label}
                {!this.props.disableSorting && (
                  <Tooltip
                    title={isColumnSortable ? 'Sort' : 'Cannot sort by this column'}
                    enterDelay={300}
                  >
                    <TableSortLabel
                      active={isCurrentSortColumn}
                      className={commonCss.ellipsis}
                      direction={isColumnSortable ? sortOrder : undefined}
                      hideSortIcon={!isColumnSortable}
                      onClick={() => this._requestSort(this.props.columns[i].sortKey)}
                    >
                      {col.label}
                    </TableSortLabel>
                  </Tooltip>
                )}
              </div>
            );
          })}
        </div>
        {/* Body */}
        <div className={commonCss.scrollContainer} style={{ minHeight: 60 }}>
          {/* Busy experience */}
          {this.state.isBusy && (
            <React.Fragment>
              <div className={commonCss.busyOverlay} />
              <CircularProgress
                size={25}
                className={commonCss.absoluteCenter}
                style={{ zIndex: zIndex.BUSY_OVERLAY }}
              />
            </React.Fragment>
          )}

          {/* Empty experience */}
          {rows.length === 0 && !!this.props.emptyMessage && !this.state.isBusy && (
            <div className={css.emptyMessage}>{this.props.emptyMessage}</div>
          )}
          {rows.map((row, i) => {
            if (row.otherFields.length !== this.props.columns.length) {
              logger.error('Rows must have the same number of cells defined in columns');
              return null;
            }
            const selected = this.isSelected(row.id);
            return (
              <div
                className={classes(
                  css.expandableContainer,
                  row.expandState === ExpandState.EXPANDED && css.expandedContainer,
                )}
                key={i}
              >
                <div
                  role='checkbox'
                  aria-checked={selected}
                  tabIndex={-1}
                  data-testid='table-row'
                  data-row-id={row.id}
                  className={classes(
                    'tableRow',
                    css.row,
                    this.props.disableSelection === true && padding(20, 'l'),
                    selected && css.selected,
                    row.expandState === ExpandState.EXPANDED && css.expandedRow,
                  )}
                  onClick={(e) => this.handleClick(e, row.id)}
                >
                  {
                    // Called as function to avoid breaking shallow rendering tests.
                    BodyRowSelectionSection({
                      disableSelection: this.props.disableSelection,
                      expandState: row.expandState,
                      isSelected: selected,
                      onExpand: (e) => this._expandButtonToggled(e, i),
                      showExpandButton: !!this.props.getExpandComponent,
                      useRadioButtons: this.props.useRadioButtons,
                      disableAdditionalSelection: this.props.disableAdditionalSelection,
                    })
                  }
                  <CustomTableRow row={row} columns={this.props.columns} />
                </div>
                {row.expandState === ExpandState.EXPANDED && this.props.getExpandComponent && (
                  <div>{this.props.getExpandComponent(i)}</div>
                )}
              </div>
            );
          })}
        </div>
        {/* Footer */}
        {!this.props.disablePaging && (
          <div className={css.footer}>
            <span className={padding(10, 'r')}>Rows per page:</span>
            <TextField
              select={true}
              variant='standard'
              className={css.rowsPerPage}
              classes={{ root: css.verticalAlignInitial }}
              slotProps={{ input: { disableUnderline: true } }}
              onChange={this._requestRowsPerPage.bind(this)}
              value={pageSize}
            >
              {[10, 20, 50, 100].map((size, i) => (
                <MenuItem key={i} value={size}>
                  {size}
                </MenuItem>
              ))}
            </TextField>

            <IconButton
              data-testid='prev-page-btn'
              onClick={() => this._pageChanged(-1)}
              disabled={!this.state.currentPage}
              size='large'
            >
              <ChevronLeft />
            </IconButton>
            <IconButton
              data-testid='next-page-btn'
              onClick={() => this._pageChanged(1)}
              disabled={this.state.currentPage >= this.state.maxPageIndex}
              size='large'
            >
              <ChevronRight />
            </IconButton>
          </div>
        )}
      </div>
    );
  }

  public async reload(loadRequest?: ListRequest): Promise<string> {
    // Override the current state with incoming request
    const request: ListRequest = Object.assign(
      {
        filter: this.state.filterStringEncoded,
        orderAscending: this.state.sortOrder === 'asc',
        pageSize: this.state.pageSize,
        pageToken: this.state.tokenList[this.state.currentPage],
        sortBy: this.state.sortBy,
      },
      loadRequest,
    );

    const reloadGeneration = ++this._activeReloadGeneration;
    let result: string;
    try {
      this.setStateSafe({
        filterStringEncoded: request.filter,
        isBusy: true,
        pageSize: request.pageSize,
        sortBy: request.sortBy,
        sortOrder: request.orderAscending ? 'asc' : 'desc',
      });

      if (request.sortBy && !request.orderAscending) {
        request.sortBy += ' desc';
      }

      const isCurrent = () => this._isMounted && reloadGeneration === this._activeReloadGeneration;
      // Callbacks may augment filters. Give every attempt a fresh copy so the
      // retry preserves the original filter rather than appending predicates twice.
      let requestFailed = false;
      const attempt = (pageToken: string | undefined) => {
        const attemptRequest = { ...request, pageToken };
        requestFailed = false;
        // Local lifecycle metadata must not become part of the API query.
        Object.defineProperties(attemptRequest, {
          isCurrent: { value: isCurrent },
          onFailure: {
            value: () => {
              requestFailed = true;
            },
          },
        });
        return this.props.reload(attemptRequest);
      };
      try {
        result = await attempt(request.pageToken);
        if (isCurrent() && !requestFailed)
          this.setStateSafe({ paginationRestartFailed: false, paginationNotice: undefined });
      } catch (error) {
        if (!(error instanceof PaginationRestartRequired)) throw error;
        if (!isCurrent()) return '';
        ++this._paginationResetGeneration;
        this._resetToFirstPage();
        this.props.updateSelection?.([]);
        this.props.onPaginationRestart?.();
        this.setStateSafe({
          paginationNotice:
            'Pagination changed after an update. This list was restarted from page one.',
          paginationRestartFailed: true,
        });
        if (!request.pageToken) {
          this.setStateSafe({ paginationNotice: error.message });
          return '';
        }
        try {
          // Exactly one retry. A first-page rejection remains visible; it must
          // never trigger another automatic restart during a mixed-version rollout.
          result = await attempt('');
          if (isCurrent()) {
            this._resetToFirstPage(result);
            this.setStateSafe({
              paginationRestartFailed: requestFailed,
              paginationNotice: requestFailed
                ? 'Pagination changed, but the first page could not be loaded. Retry this listing.'
                : 'Pagination changed after an update. This list was restarted from page one.',
            });
          }
        } catch (retryError) {
          if (isCurrent())
            this.setStateSafe({
              paginationNotice:
                retryError instanceof PaginationRestartRequired
                  ? retryError.message
                  : 'Pagination changed, but the first page could not be loaded. Retry this listing.',
            });
          return '';
        }
      }
    } finally {
      if (this._isMounted && reloadGeneration === this._activeReloadGeneration) {
        this.setStateSafe({ isBusy: false });
      }
    }
    return result;
  }

  public handleFilterChange = (event: any) => {
    const value = event.target.value;
    if (this.props.setFilterString) {
      this.props.setFilterString(value || '');
    }
    // Set state here so that the UI will be updated even if the actual filter request is debounced
    this.setStateSafe(
      { filterString: value } as any,
      async () => await this._debouncedFilterRequest(value as string),
    );
  };

  // Exposed for testing
  protected async _requestFilter(filterString?: string): Promise<void> {
    const filterStringEncoded =
      filterString && this.props.isCalledByV1
        ? this._createAndEncodeFilterV1(filterString)
        : filterString
          ? this._createAndEncodeFilterV2(filterString)
          : '';
    this.setStateSafe({ filterStringEncoded });
    await this._reloadFirstPage({ filter: filterStringEncoded, pageToken: '' });
  }

  private _createAndEncodeFilterV1(filterString: string): string {
    const filter: ApiFilter = {
      predicates: [
        {
          // TODO: remove this hardcoding once more sophisticated filtering is supported
          key: 'name',
          op: PredicateOp.IS_SUBSTRING,
          string_value: filterString,
        },
      ],
    };
    return encodeURIComponent(JSON.stringify(filter));
  }

  private _createAndEncodeFilterV2(filterString: string): string {
    const filter: V2beta1Filter = {
      predicates: [
        {
          // TODO: remove this hardcoding once more sophisticated filtering is supported
          key: 'name',
          operation: V2beta1PredicateOperation.IS_SUBSTRING,
          string_value: filterString,
        },
      ],
    };
    return encodeURIComponent(JSON.stringify(filter));
  }

  private setStateSafe(newState: Partial<CustomTableState>, cb?: () => void): void {
    if (this._isMounted) {
      this.setState(newState as any, cb);
    }
  }

  private _requestSort(sortBy?: string): void {
    if (sortBy) {
      // Set the sort column to the provided column if it's different, and
      // invert the sort order it if it's the same column
      const sortOrder =
        this.state.sortBy === sortBy ? (this.state.sortOrder === 'asc' ? 'desc' : 'asc') : 'asc';
      this.setStateSafe({ sortOrder, sortBy }, async () => {
        await this._reloadFirstPage({ pageToken: '', orderAscending: sortOrder === 'asc', sortBy });
      });
    }
  }

  private async _pageChanged(offset: number): Promise<void> {
    let newCurrentPage = this.state.currentPage + offset;
    let maxPageIndex = this.state.maxPageIndex;
    newCurrentPage = Math.max(0, newCurrentPage);
    newCurrentPage = Math.min(this.state.maxPageIndex, newCurrentPage);

    const resetGeneration = this._paginationResetGeneration;
    const reloadGeneration = this._activeReloadGeneration + 1;
    const newPageToken = await this.reload({
      pageToken: this.state.tokenList[newCurrentPage],
    });

    if (
      reloadGeneration !== this._activeReloadGeneration ||
      resetGeneration !== this._paginationResetGeneration ||
      !this._isMounted
    )
      return;

    if (newPageToken) {
      // If we're using the greatest yet known page, then the pageToken will be new.
      if (newCurrentPage + 1 === this.state.tokenList.length) {
        this.state.tokenList.push(newPageToken);
      }
    } else {
      maxPageIndex = newCurrentPage;
    }

    this.setStateSafe({ currentPage: newCurrentPage, maxPageIndex });
  }

  private async _requestRowsPerPage(
    event: React.ChangeEvent<HTMLInputElement | HTMLTextAreaElement>,
  ): Promise<void> {
    const pageSize = Number(event.target.value);
    LocalStorage.saveTablePageSize(pageSize, this._getPageId());
    await this._reloadFirstPage({ pageSize, pageToken: '' });
  }

  private async _reloadFirstPage(request: ListRequest): Promise<void> {
    const generation = this._activeReloadGeneration + 1;
    const nextToken = await this.reload(request);
    if (generation === this._activeReloadGeneration) this._resetToFirstPage(nextToken);
  }

  private _getPageId(): string | undefined {
    const pathSegments = window.location.hash
      .split('?')[0]
      .replace(/^#\//, '')
      .split('/')
      .filter(Boolean);
    if (pathSegments.length === 0) {
      return undefined;
    }
    const [root, second] = pathSegments;
    if (root === 'shared' && second === 'pipelines') {
      return 'shared/pipelines';
    }
    if (root === 'archive' && second) {
      return `${root}/${second}`;
    }
    if (second && ['details', 'new', 'lineage'].includes(second)) {
      return `${root}/${second}`;
    }
    return root;
  }

  private _resetToFirstPage(newPageToken?: string): void {
    let maxPageIndex = Number.MAX_SAFE_INTEGER;
    const newTokenList = [''];

    if (newPageToken) {
      newTokenList.push(newPageToken);
    } else {
      maxPageIndex = 0;
    }

    // Reset state, since this invalidates the token list and page counter calculations
    this.setStateSafe({
      currentPage: 0,
      maxPageIndex,
      tokenList: newTokenList,
    });
  }

  private _expandButtonToggled(e: React.MouseEvent, rowIndex: number): void {
    e.stopPropagation();
    if (this.props.toggleExpansion) {
      this.props.toggleExpansion(rowIndex);
    }
  }
}

interface SelectionSectionCommonProps {
  disableSelection?: boolean;
  isSelected: boolean;
  showExpandButton: boolean;
  useRadioButtons?: boolean;
}

interface HeaderRowSelectionSectionProps extends SelectionSectionCommonProps {
  indeterminate?: boolean;
  onSelectAll: React.ChangeEventHandler;
  disableAdditionalSelection?: boolean;
}
function HeaderRowSelectionSection({
  disableSelection,
  indeterminate,
  isSelected,
  onSelectAll,
  showExpandButton,
  useRadioButtons,
  disableAdditionalSelection,
}: HeaderRowSelectionSectionProps): React.JSX.Element | null {
  const nonEmpty = disableSelection !== true || showExpandButton;
  if (!nonEmpty) {
    return null;
  }

  return (
    <div className={classes(css.columnName, css.cell, css.selectionToggle)}>
      {/* If using checkboxes */}
      {disableSelection !== true && useRadioButtons !== true && (
        <Checkbox
          data-testid='select-all-checkbox'
          indeterminate={indeterminate}
          color='primary'
          checked={isSelected}
          onChange={onSelectAll}
          disabled={indeterminate && disableAdditionalSelection}
        />
      )}
      {/* If using radio buttons */}
      {disableSelection !== true && useRadioButtons && (
        // Placeholder for radio button horizontal space.
        <Separator orientation='horizontal' units={42} />
      )}
      {showExpandButton && <Separator orientation='horizontal' units={40} />}
    </div>
  );
}

interface BodyRowSelectionSectionProps extends SelectionSectionCommonProps {
  expandState?: ExpandState;
  onExpand: React.MouseEventHandler;
  disableAdditionalSelection?: boolean;
}
function BodyRowSelectionSection({
  disableSelection,
  expandState,
  isSelected,
  onExpand,
  showExpandButton,
  useRadioButtons,
  disableAdditionalSelection,
}: BodyRowSelectionSectionProps): React.JSX.Element {
  return (
    <>
      {/* Expansion toggle button */}
      {(disableSelection !== true || showExpandButton) && expandState !== ExpandState.NONE && (
        <div className={classes(css.cell, css.selectionToggle)}>
          {/* If using checkboxes */}
          {disableSelection !== true && useRadioButtons !== true && (
            <Checkbox
              color='primary'
              checked={isSelected}
              disabled={!isSelected && disableAdditionalSelection}
            />
          )}
          {/* If using radio buttons */}
          {disableSelection !== true && useRadioButtons && (
            <Radio color='primary' checked={isSelected} />
          )}
          {showExpandButton && (
            <IconButton
              className={classes(
                css.expandButton,
                expandState === ExpandState.EXPANDED && css.expandButtonExpanded,
              )}
              onClick={onExpand}
              aria-label='Expand'
              size='large'
            >
              <ArrowRight />
            </IconButton>
          )}
        </div>
      )}

      {/* Placeholder for non-expandable rows */}
      {expandState === ExpandState.NONE && <div className={css.expandButtonPlaceholder} />}
    </>
  );
}
