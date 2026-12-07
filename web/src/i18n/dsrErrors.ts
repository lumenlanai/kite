import { dsrTAErrors } from './dsrTAErrors'
import { dsrPHErrors } from './dsrPHErrors'
import { dsrATErrors } from './dsrATErrors'
import { dsrDFErrors } from './dsrDFErrors'
import { dsrRDErrors } from './dsrRDErrors'
import { dsrDCErrors } from './dsrDCErrors'
import { dsrUIErrors } from './dsrUIErrors'
import { dsrRMErrors } from './dsrRMErrors'
import { dsrWTErrors } from './dsrWTErrors'
import type { DSRErrorCode } from '../wire/dsrRegistry'

export const dsrErrorMessages: Partial<Record<DSRErrorCode, { zh: string; en: string }>> = {
  ...dsrTAErrors,
  ...dsrPHErrors,
  ...dsrATErrors,
  ...dsrDFErrors,
  ...dsrRDErrors,
  ...dsrDCErrors,
  ...dsrUIErrors,
  ...dsrRMErrors,
  ...dsrWTErrors,
}
